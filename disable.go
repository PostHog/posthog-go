package posthog

// Disabler is implemented by clients that can be disabled and enabled again
// at runtime. Assert a Client to it:
//
//	if d, ok := client.(posthog.Disabler); ok {
//		d.Disable()
//	}
type Disabler interface {
	// Disable makes the client behave like one built with Config.Disabled:
	// Enqueue, EnqueueAI, feature flag methods and Emails send nothing and
	// return default values and ErrSDKDisabled. Messages queued before the
	// call are still delivered by Flush, Close and the regular flush interval.
	Disable()

	// Enable lets a client disabled with Disable send data again. It does
	// nothing on a client built disabled, with Config.Disabled or without a
	// valid project API key.
	Enable()

	// IsEnabled reports whether the client can send data. It returns false
	// while the client is disabled and after Close.
	IsEnabled() bool
}

var (
	_ Disabler = (*client)(nil)
	_ Disabler = (*noopClient)(nil)
)

// Disable stops the client from sending new data. See Disabler.Disable.
func (c *client) Disable() { c.disabled.Store(true) }

// Enable lets the client send data again. See Disabler.Enable.
func (c *client) Enable() { c.disabled.Store(false) }

// Disable does nothing: the client is already disabled.
func (c *noopClient) Disable() {}

// Enable does nothing: a client built disabled stays disabled.
func (c *noopClient) Enable() {}
