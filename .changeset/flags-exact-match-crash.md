---
"posthog-go": patch
---

Fix a crash (`found bad pointer in Go heap` or a nil pointer panic) when local flag evaluation compares `exact` or `is_not` properties that hold lists or objects while other goroutines run. String encoding in that comparison no longer uses go-json's `MarshalNoEscape`.

Local `exact` and `is_not` matching on lists and objects no longer escapes `<`, `>`, `&`, U+2028 or U+2029 inside strings, so it now matches the flags service.
