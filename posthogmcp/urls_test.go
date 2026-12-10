package posthogmcp

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Cases ported from posthog-python's test_sanitize_url_credentials, with its
// explanations. Each expected value must also come back unchanged.
func TestSanitizeStringRedactsURLCredentials(t *testing.T) {
	for _, test := range []struct {
		value, want string
	}{
		{"https://example.com/guide?token=fakesecret&token=fakeaccess&empty=", "https://example.com/guide?token=%5Bredacted%5D&token=%5Bredacted%5D&empty="},
		{"https://example.com/guide?X-Goog-Credential=fakecredential&X-Goog-Signature=fakesignature", "https://example.com/guide?X-Goog-Credential=%5Bredacted%5D&X-Goog-Signature=%5Bredacted%5D"},
		{"https://example.com/guide?sig=fakesignature&Signature=fakesignature&X-Amz-Security-Token=fakesecret", "https://example.com/guide?sig=%5Bredacted%5D&Signature=%5Bredacted%5D&X-Amz-Security-Token=%5Bredacted%5D"},
		{"https://fakeuser@example.com/guide", "https://%5Bredacted%5D@example.com/guide"},
		{"https://example.com/guide?%61=hello%20world&empty=#part", "https://example.com/guide?%61=hello%20world&empty=#part"},
		{"Cannot read https://fakeuser:fakepass@example.com/guide or https://example.com/guide?token=fakesecret", "Cannot read https://%5Bredacted%5D@example.com/guide or https://example.com/guide?token=%5Bredacted%5D"},
		{"https://fakeuser:fakepass@[invalid/guide?token=fakesecret", "[redacted]"},
		{"https://app.example.com/cb#access_token=fakeaccess&token_type=bearer", "https://app.example.com/cb#access_token=%5Bredacted%5D&token_type=%5Bredacted%5D"},
		{"https://example.com/doc#section-2", "https://example.com/doc#section-2"},
		// A plain fragment is text, and text can carry an address: a match ends at
		// the first `#`, so this pass is the only one that sees that address.
		{"[a](https://public.test/#intro)[b](https://fakeuser:fakepass@private.test/doc)", "[a](https://public.test/#intro)[b](https://%5Bredacted%5D@private.test/doc)"},
		{"[a](https://public.test/#intro)[b](https://private.test/doc)", "[a](https://public.test/#intro)[b](https://private.test/doc)"},
		// A route prefix is that same plain text: it is kept verbatim, so it has to
		// be sanitized too.
		{"https://public.test/#https://fakeuser:fakepass@private.test/doc?page=1", "https://public.test/#https://%5Bredacted%5D@private.test/doc?page=1"},
		{"[a](https://public.test/#intro)[b](https://fakeuser:fakepass@private.test/doc?page=1)", "[a](https://public.test/#intro)[b](https://%5Bredacted%5D@private.test/doc?page=1)"},
		// A hash-routed URL puts the route in the fragment: it stays verbatim, and
		// only what follows the first `?` is a field list.
		{"https://example.com/#/callback?token=fakesecret", "https://example.com/#/callback?token=%5Bredacted%5D"},
		{"https://example.com/#/docs?page=2", "https://example.com/#/docs?page=2"},
		{"https://example.com/#/callback", "https://example.com/#/callback"},
		// Shape says nothing: this half of the fragment holds a `=`, so it is read
		// as fields even though it looks like a path.
		{"https://example.com/#/docs/id=1?token=fakesecret", "https://example.com/#/docs/id=1?token=%5Bredacted%5D"},
		// ... but when the half before the `?` ends in a value we just redacted,
		// that `?` may be a character of the credential rather than a boundary, so
		// what follows it goes too.
		{"https://example.com/#password=prefix?fakesecret", "https://example.com/#password=%5Bredacted%5D?[redacted]"},
		{"https://example.com/#password=prefix?token=x&page=1", "https://example.com/#password=%5Bredacted%5D?[redacted]"},
		// The head is byte-identical here — the PostHog-token pass had already
		// redacted that value — so what marks the tail as suspect is the key.
		{"https://example.com/#password=phx_EXAMPLEONLYFAKEVALUE00000000000?private-suffix", "https://example.com/#password=[redacted]?[redacted]"},
		{"https://example.com/#/docs/id=1", "https://example.com/#/docs/id=1"},
		// A field list whose key happens to start with a `/`; re-serializing the
		// redacted field percent-encodes that `/`.
		{"https://example.com/#/token=fakesecret", "https://example.com/#%2Ftoken=%5Bredacted%5D"},
		// A `?` splits a fragment in two, and each half is a field list or plain
		// text on its own terms — the half before the `?` here is fields, and the
		// half after keeps its own encoding.
		{"https://example.com/#access_token=fakesecret&next=https://other.test/?page=1", "https://example.com/#access_token=%5Bredacted%5D&next=https%3A%2F%2Fother.test%2F?page=1"},
		{"https://example.com/#/token=fakesecret&next=https://other.test/?page=1", "https://example.com/#%2Ftoken=%5Bredacted%5D&next=https%3A%2F%2Fother.test%2F?page=1"},
		// A `;` is a field separator to some servers and a value character to
		// others, so a value holding one goes whole rather than being split: the
		// legacy field is still redacted, and `password=pre;fix` keeps its tail
		// out of the payload.
		{"https://example.com/x?a=1;token=fakesecret", "https://example.com/x?a=%5Bredacted%5D"},
		{"https://example.com/guide?password=prefix;remainingsecret", "https://example.com/guide?password=%5Bredacted%5D"},
		{"https://example.com/x?a=1;b=2", "https://example.com/x?a=1;b=2"},
		// A `;` inside a KEY names the credential just as a `-` or `_` would.
		{"https://example.com/?download;token=fakesecret", "https://example.com/?download%3Btoken=%5Bredacted%5D"},
		// Neither a `;` nor the fragment's own `?` ends a value that is already
		// open, so the address behind one stays with its field and goes with it.
		{"https://example.com/?password=prefix;https://private.example/remainingsecret", "https://example.com/?password=%5Bredacted%5D"},
		{"https://example.com/#password=prefix?https://private.example/remainingsecret", "https://example.com/#password=%5Bredacted%5D?[redacted]"},
		// Attached the same way, but this head holds no credential, so the tail is
		// sanitized as the text it is.
		{"https://example.com/#/docs/id=1?https://fakeuser:fakepass@x.test/doc", "https://example.com/#/docs/id=1?https://%5Bredacted%5D@x.test/doc"},
		// ... while a `?` that opens no value still divides: the address after it
		// is its own.
		{"https://example.com/?a=1#b?https://fakeuser:fakepass@x.test/doc", "https://example.com/?a=1#b?https://%5Bredacted%5D@x.test/doc"},
		{"https://example.com/x?jwt=fakejwt&sessionid=fakesession&code=fakecode&country_code=BR", "https://example.com/x?jwt=%5Bredacted%5D&sessionid=%5Bredacted%5D&code=%5Bredacted%5D&country_code=BR"},
		// A redacted LAST field takes the split-off punctuation with it: the
		// punctuation may be the credential's own tail (`?password=hunter2!!!`).
		{"See https://example.com/x?sig=fakesignature, then retry.", "See https://example.com/x?sig=%5Bredacted%5D then retry."},
		{"Failed (https://example.com/x?sig=fakesignature).", "Failed (https://example.com/x?sig=%5Bredacted%5D"},
		{"See https://example.com/x?password=fakepass!, then retry.", "See https://example.com/x?password=%5Bredacted%5D then retry."},
		// ... but only the last field: anything after it proves where the URL ended.
		{"See https://example.com/x?sig=fakesignature&page=2, then retry.", "See https://example.com/x?sig=%5Bredacted%5D&page=2, then retry."},
		{"See https://example.com/x?sig=fakesignature#intro, then retry.", "See https://example.com/x?sig=%5Bredacted%5D#intro, then retry."},
		{"Failed (https://example.com/x?a=b).", "Failed (https://example.com/x?a=b)."},
		{"resource_https://fakeuser:fakepass@example.com/doc", "resource_https://%5Bredacted%5D@example.com/doc"},
		{"https://gitlab.example.com/api?private_token=fakesecret&oauth_signature=fakesignature&id_token=fakeaccess&subscription-key=fakekey&sort_key=name", "https://gitlab.example.com/api?private_token=%5Bredacted%5D&oauth_signature=%5Bredacted%5D&id_token=%5Bredacted%5D&subscription-key=%5Bredacted%5D&sort_key=%5Bredacted%5D"},
		{"https://gateway.example.com/fetch?url=https://svc:fakepass@internal.example.com/doc%3Ftoken%3Dfakesecret", "https://gateway.example.com/fetch?url=%5Bredacted%5D"},
		{"https://en.wikipedia.org/wiki/Foo_(bar)", "https://en.wikipedia.org/wiki/Foo_(bar)"},
		{"https://fakeuser:fakepass@en.wikipedia.org/wiki/Foo_(bar).", "https://%5Bredacted%5D@en.wikipedia.org/wiki/Foo_(bar)."},
		{"file:///guide.md", "file:///guide.md"},
		// An MCP resource uri need not have an authority, so the `//` is optional.
		// `urlunsplit` re-serializes an authority-less `file:` uri as `file:///`,
		// which is also what JS's `new URL()` produces.
		{"file:/guide.md?token=fakesecret", "file:///guide.md?token=%5Bredacted%5D"},
		{"resource:guide?token=fakesecret", "resource:guide?token=%5Bredacted%5D"},
		{"see:resource:guide?token=fakesecret", "see:resource:guide?token=%5Bredacted%5D"},
		// An optional authority over-matches prose, which costs nothing: a match
		// with nothing to redact is returned byte-for-byte.
		{"Error: see resource:guide.", "Error: see resource:guide."},
		{"Meet at12:30 today", "Meet at12:30 today"},
		{"resource:guide", "resource:guide"},
		// A match that holds a prose word in front of the address, or two addresses
		// run together, is split at the second address and each part sanitized on
		// its own — otherwise the second one hides in the first one's path.
		{"Failed URL:https://fakeuser:fakepass@example.com/doc", "Failed URL:https://%5Bredacted%5D@example.com/doc"},
		{"URL:https://example.com/x?token=fakesecret", "URL:https://example.com/x?token=%5Bredacted%5D"},
		{"Note:https://example.com/doc", "Note:https://example.com/doc"},
		{"a:b:https://fakeuser:fakepass@example.com/doc", "a:b:https://%5Bredacted%5D@example.com/doc"},
		{"https://example.com/doc,https://fakeuser:fakepass@other.example.com/doc", "https://example.com/doc,https://%5Bredacted%5D@other.example.com/doc"},
		// An adjacent address is adjacent wherever it sits: a query key holds one
		// as readily as a path, and a key is never redacted on its own.
		{"[a](https://public.test/?download)[b](https://fakeuser:fakepass@private.test/doc)", "[a](https://public.test/?download)[b](https://%5Bredacted%5D@private.test/doc)"},
		// ... unless it sits in a field's value, where splitting it off would cut
		// that value in two and publish the tail. The nearest structural character
		// before the authority decides: `=` means value, `/` and the field
		// separators mean a new address.
		{"https://host/x?token=foo%20https://secret.test/private", "https://host/x?token=%5Bredacted%5D"},
		// A second `?` inside a value is a character of that value, not a
		// delimiter, so the address after it belongs to the token.
		{"https://example.com/?token=prefix?https://secret.example/private", "https://example.com/?token=%5Bredacted%5D"},
		{"https://example.com/?q=see,https://fakeuser:fakepass@x.test/doc", "https://example.com/?q=%5Bredacted%5D"},
		{"https://host/a=b/c,https://fakeuser:fakepass@x.test/doc", "https://host/a=b/c,https://%5Bredacted%5D@x.test/doc"},
		// Only the fields region holds values, so a `=` in the path never makes
		// the address that follows it part of one.
		{"https://example.com/redirect=https://fakeuser:fakepass@private.example.com/doc", "https://example.com/redirect=https://%5Bredacted%5D@private.example.com/doc"},
		{"https://example.com/?https://fakeuser:fakepass@x.test/doc", "https://example.com/?https://%5Bredacted%5D@x.test/doc"},
		// The closing `)` goes with the redacted trailing field, by the rule above:
		// punctuation after a rewritten last field may be the credential's own.
		{"[a](https://example.com/a)[b](https://example.com/b?token=fakesecret)", "[a](https://example.com/a)[b](https://example.com/b?token=%5Bredacted%5D"},
		// An authority after the first `?` is a query value, not a second address:
		// the outer URI is parsed whole, which is what redacts its own password.
		{"file:/guide?password=fakepass&url=https://example.com", "file:///guide?password=%5Bredacted%5D&url=https%3A%2F%2Fexample.com"},
		// The `+` decodes to a space, so the inner address is part of the token's
		// value and goes with it.
		{"resource:g?token=fakesecret+https://fakeuser:fakepass@b", "resource:g?token=%5Bredacted%5D"},
		// The credential detectors run before the URL pass: rewriting a URL can
		// push a word past the window the detector scans, and a known token format
		// in a long URL would survive.
		{"https://example.com/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa?ref=ghp_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA&token=x", "[redacted]"},
		{"https://example.com/o'reilly?token=fakesecret", "https://example.com/o'reilly?token=%5Bredacted%5D"},
		{"https://fakeuser:fake'pass@example.com/doc", "https://%5Bredacted%5D@example.com/doc"},
		// A string that is nothing but a URL has no prose, so its tail belongs to
		// the URL: `!!!` is part of the password, `.` is part of the path.
		{"https://example.com/login?password=fakepass!!!", "https://example.com/login?password=%5Bredacted%5D"},
		{"https://example.com/x?a=b.", "https://example.com/x?a=b."},
		// One level of nesting is sanitized; a value still carrying a URL past that
		// is dropped rather than trusted.
		{"https://gateway.example.com/fetch?url=https%3A%2F%2Fgateway2.example.com%2Ffetch%3Furl%3Dhttps%253A%252F%252Finternal.test%252Fdoc%253Ftoken%253Dfakesecret", "https://gateway.example.com/fetch?url=%5Bredacted%5D"},
		// PostHog tokens are redacted before the URL is rewritten: percent-encoding
		// the `/` would put `%2F` where the token pattern's `\bph` boundary needs a
		// word boundary.
		{"https://example.com/?ref=/phx_EXAMPLEONLYFAKEVALUE00000000000&token=fakesecret", "https://example.com/?ref=%2F%5Bredacted%5D&token=%5Bredacted%5D"},
		{"Read 'https://example.com/x?sig=fakesignature' first.", "Read 'https://example.com/x?sig=%5Bredacted%5D first."},
		// Neither the fragment text pass nor the address split may recurse per URL.
		{strings.Repeat("resource:x#", 10_000) + "intro", "resource:x#resource:x#[redacted]"},
		{
			strings.Repeat("https://a.test/x,", 10_000) + "https://fakeuser:fakepass@b.test/doc",
			strings.Repeat("https://a.test/x,", 10_000) + "https://%5Bredacted%5D@b.test/doc",
		},
		// Characters NFKC folds into a delimiter make the netloc invalid, so the
		// userinfo they would hide goes with the URL.
		{"https://fakeuser：fakepass＠example.com/doc", "[redacted]"},
		{"HTTPS://fakeuser@example.com/doc", "https://%5Bredacted%5D@example.com/doc"},
		{"https://[::1]/x?token=fakesecret", "https://[::1]/x?token=%5Bredacted%5D"},
		{"see https://[V1.x]/x?token=abc now", "see [redacted] now"},
		{"see https://[v1.x]/x?token=abc now", "see https://[v1.x]/x?token=%5Bredacted%5D now"},
		{"see https://[fe80::1%a%b]/x?token=abc now", "see [redacted] now"},
		{"see https://[fe80::1%eth0]/x?token=abc now", "see https://[fe80::1%eth0]/x?token=%5Bredacted%5D now"},
		{"https://[127.0.0.1]/x?token=fakesecret", "[redacted]"},
		{"https://example.com/x?token%0A=fakesecret", "https://example.com/x?token%0A=%5Bredacted%5D"},
		{"https://example.com/x?q=%E2%82&token=fakesecret", "https://example.com/x?q=%EF%BF%BD&token=%5Bredacted%5D"},
	} {
		assert.Equal(t, test.want, sanitizeString(test.value), test.value)
		assert.Equal(t, test.want, sanitizeString(test.want), "sanitizing twice: "+test.value)
	}
}

func TestSanitizeStringURLBounds(t *testing.T) {
	for _, test := range []struct {
		name      string
		uri       string
		oversized bool
	}{
		{"length limit", "https://example.com/" + strings.Repeat("a/", 4086), false},
		{"length over limit", "https://example.com/" + strings.Repeat("a/", 4086) + "a", true},
		{"field limit", "https://example.com/?" + strings.Repeat("page=1&", 127) + "page=1", false},
		{"fields over limit", "https://example.com/?" + strings.Repeat("page=1&", 128) + "page=1", true},
		{"empty fields", "https://example.com/?" + strings.Repeat("&", 128) + "token=fakesecret", true},
		// The length bound guards authority parsing, so it must not swallow a
		// long data uri, and invalid base64 keeps the binary gate from taking it.
		{"authority-less over limit", "data:application/octet-stream;base64,AAAA%ZZ" + strings.Repeat("A", 10_000), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			want := test.uri
			if test.oversized {
				want = redactedValue
			}
			assert.Equal(t, want, sanitizeString(test.uri))
			assert.Equal(t, "Cannot read "+want, sanitizeString("Cannot read "+test.uri))
		})
	}
}

func TestSanitizeResourceNameKeepsIdentifiersAndRedactsURIs(t *testing.T) {
	for _, test := range []struct {
		value, want string
	}{
		// A tool name is an identifier: the entropy detector would read this one
		// as a credential and cost every per-tool metric.
		{"Get_Organization_Memberships", "Get_Organization_Memberships"},
		{"https://fakeuser:fakepass@example.com/doc", "https://%5Bredacted%5D@example.com/doc"},
		{"https://example.com/guide?token=fakesecret", "https://example.com/guide?token=%5Bredacted%5D"},
		{"resource:guide?token=fakesecret", "resource:guide?token=%5Bredacted%5D"},
		{"see:resource:guide?token=fakesecret", "see:resource:guide?token=%5Bredacted%5D"},
		{"query_phx_EXAMPLEONLYFAKEVALUE00000000000", "query_phx_EXAMPLEONLYFAKEVALUE00000000000"},
		{"query phx_EXAMPLEONLYFAKEVALUE00000000000", "query [redacted]"},
	} {
		assert.Equal(t, test.want, sanitizeResourceName(test.value), test.value)
	}
	assert.Equal(t, redactedValue, sanitizeString("Get_Organization_Memberships"))
}

// A relative reference carries credentials as readily as an absolute URL: a
// scheme-relative one in its userinfo, a path-relative one in its fields. A
// path-relative reference with no query or fragment holds nothing to redact.
func TestSanitizeStringRedactsRelativeURLCredentials(t *testing.T) {
	for _, test := range []struct {
		value, want string
	}{
		{"/callback?code=fakesecret", "/callback?code=%5Bredacted%5D"},
		{"Redirected to /callback?code=fakesecret then stopped", "Redirected to /callback?code=%5Bredacted%5D then stopped"},
		{"./cb?token=fakesecret", "./cb?token=%5Bredacted%5D"},
		// A string that is one query or fragment has no prose around it, so
		// its tail belongs to the reference, as for an absolute URL.
		{"?token=fakesecret&a=b)", "?token=%5Bredacted%5D&a=b%29"},
		{"../cb?state=xyz&token=fakesecret", "../cb?state=xyz&token=%5Bredacted%5D"},
		{"?access_token=fakesecret", "?access_token=%5Bredacted%5D"},
		{"callback?code=fakesecret", "callback?code=%5Bredacted%5D"},
		{"#access_token=fakesecret&state=xyz", "#access_token=%5Bredacted%5D&state=xyz"},
		{"[b](/cb#access_token=fakesecret)", "[b](/cb#access_token=%5Bredacted%5D"},
		// Without its own scheme, a scheme-relative userinfo must not be read as
		// one: `fakeuser:` is not a scheme here.
		{"//fakeuser:fakepass@example.com/doc", "//%5Bredacted%5D@example.com/doc"},
		{"Fetch //fakeuser:fakepass@example.com/doc failed", "Fetch //%5Bredacted%5D@example.com/doc failed"},
		{"//example.com/x?token=fakesecret", "//example.com/x?token=%5Bredacted%5D"},
		// A scheme-relative address run onto another is split off like an
		// absolute one, so it cannot hide in the first one's path.
		{"https://example.com/x,//fakeuser:fakepass@private.example.com/doc", "https://example.com/x,//%5Bredacted%5D@private.example.com/doc"},
		{"/doc,//fakeuser:fakepass@private.example.com/doc", "/doc,//%5Bredacted%5D@private.example.com/doc"},
		{"https://a.test//b?page=1", "https://a.test//b?page=1"},
		// Each split-off address has fields of its own: a `=` in the first
		// one's path does not make the next address part of a value.
		{"?https://a.test/x=1,https://fakeuser:fakepass@b.test/", "?https://a.test/x=1,https://%5Bredacted%5D@b.test/"},
		{"see #https://a.test/x=1,//fakeuser:fakepass@b.test/ ok", "see #https://a.test/x=1,//%5Bredacted%5D@b.test/ ok"},
		{"?https://a.test/path=https://fakeuser:fakepass@b.test/", "?https://a.test/path=https://%5Bredacted%5D@b.test/"},
		{"#https://a.test/path=https://fakeuser:fakepass@b.test/", "#https://a.test/path=https://%5Bredacted%5D@b.test/"},
		{"?https://a.test?https://a.test/p=https://fakeuser:fakepass@b.test/", "?https://a.test?https://a.test/p=https://%5Bredacted%5D@b.test/"},
		// An `&` closes the value before it, so an address after one is its own.
		{"https://h.test/?a=x&https://fakeuser:fakepass@b.test/doc", "https://h.test/?a=x&https://%5Bredacted%5D@b.test/doc"},
		// ... but a bare `//` in the fields region belongs to its field: split
		// off, it would read the fields after it as its authority.
		{"https://h.test/?a=1&b//c&token=fakesecret", "https://h.test/?a=1&b%2F%2Fc=&token=%5Bredacted%5D"},
		{"https://h.test/path?//cdn.example.com&token=fakesecret", "https://h.test/path?%2F%2Fcdn.example.com=&token=%5Bredacted%5D"},
		{"https://h.test/#a=1&b//c&access_token=fakesecret", "https://h.test/#a=1&b%2F%2Fc=&access_token=%5Bredacted%5D"},
		{"https://h.test/?//fakeuser:fakepass@x.test/doc", "https://h.test/?%5Bredacted%5D="},
		// Nested one level, as a field value.
		{"https://gateway.example.com/fetch?next=/callback%3Fcode%3Dfakesecret", "https://gateway.example.com/fetch?next=%5Bredacted%5D"},
		{"https://gateway.example.com/fetch?next=//fakeuser:fakepass@internal.example.com/doc", "https://gateway.example.com/fetch?next=%5Bredacted%5D"},
		{"https://example.com/#next=/callback%3Fcode%3Dfakesecret", "https://example.com/#next=%5Bredacted%5D"},
		// A `=` makes a value read as a field just as a `;` does, so a value
		// that binds a credential goes whole.
		{"/login?next=password=fakesecret", "/login?next=%5Bredacted%5D"},
		{"https://a.test/?next=token=fakesecret&page=2", "https://a.test/?next=%5Bredacted%5D&page=2"},
		{"https://a.test/?q=a=b", "https://a.test/?q=a=b"},
		// A nested address with a query is dropped whole, however deep its
		// credential sits.
		{"https://a.test/?next=https%3A%2F%2Fb.test%2F%3Fr%3D%2Fcb%253Fcode%253Dfakesecret", "https://a.test/?next=%5Bredacted%5D"},
		{"https://a.test/?next=https%3A%2F%2Fb.test%2F%3Fr%3D%252F%252Ffakeuser%253Afakepass%2540c.test", "https://a.test/?next=%5Bredacted%5D"},
		// Nothing to redact: returned byte-for-byte.
		{"/docs/intro", "/docs/intro"},
		{"See /docs?page=2.", "See /docs?page=2."},
		{"Read /usr/local/lib/app.py and/or retry?", "Read /usr/local/lib/app.py and/or retry?"},
		{"// TODO: fix //later", "// TODO: fix //later"},
		{"x = 1 // note", "x = 1 // note"},
		{"See issue #123. What?", "See issue #123. What?"},
		{"///", "///"},
		{`{"next": "/cb?token=fakesecret"}`, `{"next": "/cb?token=%5Bredacted%5D"}`},
		{"see /cb?token=fakesecret, then retry", "see /cb?token=%5Bredacted%5D then retry"},
		// An authority the parser rejects fails closed, as for an absolute URL.
		{"//[oops", "[redacted]"},
		{"Why?Because=reasons", "Why?Because=reasons"},
	} {
		assert.Equal(t, test.want, sanitizeString(test.value), test.value)
		assert.Equal(t, test.want, sanitizeString(test.want), "sanitizing twice: "+test.value)
	}
}

func TestSanitizeStringBoundsSchemeRelativeURLs(t *testing.T) {
	atLimit := "//example.com/" + strings.Repeat("a/", 4089)
	assert.Equal(t, atLimit, sanitizeString(atLimit))
	assert.Equal(t, redactedValue, sanitizeString(atLimit+"a"))
}

// The URL pass alone, on inputs the earlier secret-token detector would take
// whole: each output is also posthog-python's `_sanitize_urls` output.
func TestSanitizeURLsRedactsFieldsOfRelativeReferences(t *testing.T) {
	for _, test := range []struct {
		value, want string
	}{
		{"/cb?a=1&b//c&token=fakesecret", "/cb?a=1&b%2F%2Fc=&token=%5Bredacted%5D"},
		// A key that holds an address has its user info redacted.
		{"?//fakeuser:fakepass@private.example.com/&page=2", "?%5Bredacted%5D=&page=2"},
		// A key that is an address with its own query names the field that
		// follows its `?`.
		{"https://h.test/?//x.test/cb?token=fakesecret", "https://h.test/?%2F%2Fx.test%2Fcb%3Ftoken=%5Bredacted%5D"},
		{"/r?//x.test/cb?token=fakesecret", "/r?%2F%2Fx.test%2Fcb%3Ftoken=%5Bredacted%5D"},
		{"/r?//x.test/cb?code=fakesecret", "/r?%2F%2Fx.test%2Fcb%3Fcode=%5Bredacted%5D"},
		// A decoded `&` or `#` would cut a nested credential and publish its
		// tail, so a nested address that held one encoded goes whole once
		// anything in it is redacted.
		{"/fetch?url=https://h.test/?password=pre%26fakesecret", "/fetch?url=%5Bredacted%5D"},
		{"https://x.test/fetch?url=https://h.test/?password=pre%26fakesecret", "https://x.test/fetch?url=%5Bredacted%5D"},
		{"/fetch?url=https://h.test/?password=pre%23fakesecret", "/fetch?url=%5Bredacted%5D"},
		{"/fetch?url=https://h2.test/?sig=abc%23fakesecret", "/fetch?url=%5Bredacted%5D"},
		// Any mark that could open user info, a field, a query or a fragment,
		// carry an escape, or end a URL match makes a nested address not plain.
		{"/fetch?url=https://h.test/a+b", "/fetch?url=%5Bredacted%5D"},
		{"/fetch?url=https://h.test/a%22b", "/fetch?url=%5Bredacted%5D"},
		{"/fetch?url=https://h.test/a%3Cb", "/fetch?url=%5Bredacted%5D"},
		{"/fetch?url=https://h.test/a%3Eb", "/fetch?url=%5Bredacted%5D"},
		{"/fetch?url=https://h.test/a%3Fb", "/fetch?url=%5Bredacted%5D"},
		{"/fetch?url=https://h.test/a%23b", "/fetch?url=%5Bredacted%5D"},
		{"/fetch?url=https://h.test/a%40b", "/fetch?url=%5Bredacted%5D"},
		{"/fetch?url=https://h.test/a%3Bb", "/fetch?url=%5Bredacted%5D"},
		{"/fetch?url=https://h.test/a%26b", "/fetch?url=%5Bredacted%5D"},
		{"/fetch?url=https://h.test/a%3Db", "/fetch?url=%5Bredacted%5D"},
		{"/fetch?url=https://h.test/a%2525b", "/fetch?url=%5Bredacted%5D"},
		// A key that names its field after a `;` or a decoded `#` is judged by
		// that field; a key that is an address without user info stays.
		{"https://h.test/?download;code=fakesecret", "https://h.test/?download%3Bcode=%5Bredacted%5D"},
		{"https://h.test/?a%23token=fakesecret", "https://h.test/?a%23token=%5Bredacted%5D"},
		{"/r?https://h.test/docs=1", "/r?https://h.test/docs=1"},
		{"/r?user@example.com=1", "/r?user@example.com=1"},
		// A plain nested address, with no user info, query or fragment, stays.
		{"/fetch?url=https://h.test/docs/intro", "/fetch?url=https://h.test/docs/intro"},
		{"?redirect_uri=https%3A%2F%2Fapp.test%2Fauth%2Fcallback", "?redirect_uri=https%3A%2F%2Fapp.test%2Fauth%2Fcallback"},
		{"/fetch?url=https://h.test/?q=a%26b", "/fetch?url=%5Bredacted%5D"},
		// A legacy `;` field in a nested query names its credential too.
		{"https://gateway.test/?next=https://app.test/cb?download;code=fakesecret", "https://gateway.test/?next=%5Bredacted%5D"},
		{"https://h.test/#next=#file:/guide#token=fakesecret", "https://h.test/#next=%5Bredacted%5D"},
		// A `?` or `#` that no URL match can start does not end the field list.
		{"see https://h.test/?next=x?+;password=fakesecret ok", "see https://h.test/?next=%5Bredacted%5D ok"},
		{"https://h.test/?next=a=1?%3E;token=abc", "https://h.test/?next=%5Bredacted%5D"},
		// Only a key-only field is kept as written; prose punctuation trimmed off
		// a value leaves it empty, not absent.
		{"see https://h.test/?password=!!! ok", "see https://h.test/?password=%5Bredacted%5D ok"},
		// A decoded `"`, `<` or `>` cuts a nested signature as a space would.
		{"/fetch?url=https://h2.test/?sig=abc%22def", "/fetch?url=%5Bredacted%5D"},
		{"https://h.test/fetch?url=https://h2.test/?sig=abc%3Cdef", "https://h.test/fetch?url=%5Bredacted%5D"},
		{"https://h.test/fetch?target=https://svc:Zm9v%2FYmFy@db.internal/", "https://h.test/fetch?target=%5Bredacted%5D"},
		{"/r?//fakeuser:fakepass@x.test/cb?token=fakesecret", "/r?%5Bredacted%5D=%5Bredacted%5D"},
		{"/login?next=a%3D1%26password%3Dfakesecret", "/login?next=%5Bredacted%5D"},
		{"https://a.test/?next=a%3D1%3B%20password%3Dfakesecret", "https://a.test/?next=%5Bredacted%5D"},
		// A redirect whose path holds a credential word stays when it is plain;
		// one with a query of its own goes whole.
		{"/login?next=/auth/login", "/login?next=/auth/login"},
		{"/login?next=/auth/login?r=/home", "/login?next=%5Bredacted%5D"},
		{"?redirect_uri=https%3A%2F%2Fapp.test%2Fauth%2Fcallback%3Fstate%3Dxyz", "?redirect_uri=%5Bredacted%5D"},
		// Decoding a nested address can hide its user info, so such a value goes
		// whole: `%2F` would end the authority before its `@`, and `+` would cut
		// a signature into words.
		{"/fetch?target=https://svc:Zm9v%2FYmFy@db.internal/", "/fetch?target=%5Bredacted%5D"},
		{"/fetch?target=//svc:Zm9v%3FYmFy@db.internal/", "/fetch?target=%5Bredacted%5D"},
		{"/login?next=https://app.test/cb?sig=AB+CD+EF", "/login?next=%5Bredacted%5D"},
		// An empty value has nothing to redact, so code such as `user?.token`
		// is kept.
		{"foo(session?.token) and user?.password;", "foo(session?.token) and user?.password;"},
	} {
		assert.Equal(t, test.want, sanitizeURLs(test.value, true), test.value)
		assert.Equal(t, test.want, sanitizeURLs(test.want, true), "sanitizing twice: "+test.value)
	}
}

// A key spends the nesting budget as a value does: an address in a key two
// levels down is dropped rather than parsed again, so nested keys cannot
// recurse without bound.
func TestSanitizeURLsBoundsAddressesInKeys(t *testing.T) {
	deep := strings.Repeat("?", 50) + strings.Repeat("a", 32_768) + "@h"
	assert.NotContains(t, sanitizeURLs(deep, true), strings.Repeat("a", 64))
	assert.Equal(t, "?%5Bredacted%5D=", sanitizeURLs("?//u:p@h.test/?//v:q@i.test/", true))
}
