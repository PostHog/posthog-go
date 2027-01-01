package posthoglaravel

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"go.laravel.com/queue"
	"go.laravel.com/web"

	"github.com/posthog/posthog-go/v2"
)

const (
	// The limits of the exception-event-metadata spec.
	maxExceptions = 50
	maxMembers    = 1000
)

// wrapperTypes only carry a message or wrap another error, so they don't say
// what failed.
var wrapperTypes = []string{"errors.errorString", "errors.joinError", "fmt.wrapError", "fmt.wrapErrors", "web.Error"}

// newException builds the $exception event of err. mechanism describes its
// capture, and location is the file and line that failed with it, or "".
func newException(err error, mechanism *posthog.ExceptionMechanism, source, location string) posthog.Exception {
	list := exceptionList{}
	list.add(err, nil, "")

	first := &list.items[0]
	linkage := first.Mechanism
	first.Mechanism = mechanism
	mechanism.ExceptionId = linkage.ExceptionId
	mechanism.Synthetic = posthog.Ptr(false)
	if _, stack, ok := panicOf(err); ok {
		mechanism.Type = mechanismPanic
		first.Stacktrace = parseStack(stack)
	} else if file, line, ok := parseFileLine(location); ok {
		first.Stacktrace = rawStack(frame(file, line, ""))
	}
	return posthog.Exception{
		ExceptionList: list.items,
		Properties: posthog.NewProperties().
			Set("$exception_level", "error").
			Set("$exception_source", source),
	}
}

type exceptionList struct {
	items   []posthog.ExceptionItem
	path    []error
	members int
}

// add appends err and the errors it wraps, depth first.
func (l *exceptionList) add(err error, parent *int, relationship string) {
	if err == nil || len(l.items) >= maxExceptions || slices.ContainsFunc(l.path, func(outer error) bool { return sameReference(outer, err) }) {
		return
	}
	id := len(l.items)
	item := posthog.ExceptionItem{Type: typeName(err), Value: err.Error(), Mechanism: &posthog.ExceptionMechanism{ExceptionId: &id}}
	if value, _, ok := panicOf(err); ok {
		item.Type, item.Value = "panic", fmt.Sprint(value)
	}
	if item.Value == "" {
		item.Value = item.Type
	}
	if parent != nil {
		item.Mechanism.Type, item.Mechanism.ParentId, item.Mechanism.Source = "chained", parent, relationship
	}
	l.items = append(l.items, item)

	l.path = append(l.path, err)
	defer func() { l.path = l.path[:len(l.path)-1] }()
	if value, _, ok := panicOf(err); ok {
		cause, _ := value.(error)
		l.add(cause, &id, "cause")
		return
	}
	switch wrapper := err.(type) {
	case interface{ Unwrap() error }:
		l.add(wrapper.Unwrap(), &id, "cause")
	case interface{ Unwrap() []error }:
		for _, member := range wrapper.Unwrap() {
			if l.members >= maxMembers || len(l.items) >= maxExceptions {
				return
			}
			l.members++
			l.add(member, &id, "member")
		}
	}
}

// sameReference reports whether a and b are one pointer, which is the only way
// an error can wrap itself.
func sameReference(a, b error) bool {
	return reflect.ValueOf(a).Kind() == reflect.Pointer && sameError(a, b)
}

func panicOf(err error) (value any, stack []byte, ok bool) {
	switch panicked := err.(type) {
	case *web.PanicError:
		return panicked.Value, panicked.Stack, true
	case *queue.PanicError:
		return panicked.Value, panicked.Stack, true
	}
	return nil, nil, false
}

// typeName names err by its Go type, such as fs.PathError, looking through
// types that only wrap another error.
func typeName(err error) string {
	own := strings.TrimLeft(reflect.TypeOf(err).String(), "*")
	for depth := 0; err != nil && depth < maxExceptions; depth++ {
		if _, _, ok := panicOf(err); ok {
			return "panic"
		}
		name := strings.TrimLeft(reflect.TypeOf(err).String(), "*")
		if !slices.Contains(wrapperTypes, name) {
			return name
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok && len(joined.Unwrap()) > 0 {
			err = joined.Unwrap()[0]
			continue
		}
		err = errors.Unwrap(err)
	}
	return own
}

// parseStack reads the stack of a panic, which Laravel already cut to start at
// the frame that panicked.
func parseStack(stack []byte) *posthog.ExceptionStacktrace {
	lines := strings.Split(string(stack), "\n")
	var frames []posthog.StackFrame
	// After the goroutine's line, each frame is a function line and a file line.
	for i := 1; i+1 < len(lines); i += 2 {
		if file, line, ok := parseFileLine(lines[i+1]); ok {
			frames = append(frames, frame(file, line, functionName(lines[i])))
		}
	}
	if len(frames) == 0 {
		return nil
	}
	// The wire order is outermost first.
	slices.Reverse(frames)
	return rawStack(frames...)
}

// functionName returns the function of a stack line, such as
// app/handlers.(*Cart).Show(0xc000012345), without its arguments.
func functionName(line string) string {
	name := strings.TrimPrefix(strings.TrimSpace(line), "created by ")
	name, _, _ = strings.Cut(name, " in goroutine ")
	if strings.HasSuffix(name, ")") {
		if open := strings.LastIndex(name, "("); open > 0 {
			name = name[:open]
		}
	}
	// Go escapes the dots of a package path's last element, as in go%2elaravel%2ecom.
	return strings.ReplaceAll(name, "%2e", ".")
}

func parseFileLine(text string) (string, int, bool) {
	text, _, _ = strings.Cut(strings.TrimSpace(text), " +0x")
	colon := strings.LastIndex(text, ":")
	if colon <= 0 {
		return "", 0, false
	}
	line, err := strconv.Atoi(text[colon+1:])
	return text[:colon], line, err == nil
}

func frame(file string, line int, function string) posthog.StackFrame {
	return posthog.StackFrame{
		Filename: file,
		LineNo:   line,
		Function: function,
		InApp:    inApp(file, function),
		Platform: "go",
	}
}

// libraryRoots are the first elements of the standard library packages that
// run an application's handlers and jobs. SimpleInAppDecider only knows paths,
// and a Go installation can be anywhere.
var libraryRoots = []string{"runtime", "reflect", "net", "internal", "sync", "context", "testing"}

func inApp(file, function string) bool {
	root := function
	if end := strings.IndexAny(function, "./"); end >= 0 {
		root = function[:end]
	}
	if slices.Contains(libraryRoots, root) || strings.HasPrefix(function, "go.laravel.com") || strings.HasPrefix(function, "github.com/posthog/posthog-go/posthoglaravel/v2.") {
		return false
	}
	return posthog.SimpleInAppDecider(runtime.Frame{File: file, Function: function})
}

func rawStack(frames ...posthog.StackFrame) *posthog.ExceptionStacktrace {
	return &posthog.ExceptionStacktrace{Type: "raw", Frames: frames}
}
