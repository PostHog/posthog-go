package posthog

// Disabler is implemented by clients that can be disabled and enabled again
// at runtime. A client disabled with Disable or built with Config.Disabled
// sends again after Enable. A client without a valid project API key (empty,
// whitespace or a personal phx_ key) stays disabled. Assert a Client to it:
//
//	if d, ok := client.(posthog.Disabler); ok {
//		d.Disable()
//	}
type Disabler interface {
	// Disable makes the client behave like one built with Config.Disabled:
	// Enqueue, EnqueueAI, feature flag methods and Emails send nothing and
	// return default values and ErrSDKDisabled, and local feature flag
	// definitions stop refreshing. Messages queued before the
	// call are still delivered by Flush, Close and the regular flush interval.
	Disable()

	// Enable lets a client disabled with Disable or built with
	// Config.Disabled send data again. On a client built disabled, the first
	// Enable starts loading local feature flag definitions, which it skipped
	// at startup. If a scheduled poll for local feature flag definitions was
	// skipped while disabled, Enable starts a reload in the background without
	// waiting for it; call ReloadFeatureFlagsWithContext to wait for fresh
	// definitions. Enable does nothing after Close or on a client without a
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
func (c *client) Disable() {
	c.disableMu.Lock()
	defer c.disableMu.Unlock()
	c.disabled.Store(true)
	if c.featureFlagsPoller != nil {
		c.featureFlagsPoller.setPaused(true)
	}
}

// Enable lets the client send data again. See Disabler.Enable.
func (c *client) Enable() {
	c.disableMu.Lock()
	defer c.disableMu.Unlock()
	if c.closed.Load() {
		return
	}
	c.disabled.Store(false)
	if c.featureFlagsPoller != nil {
		c.featureFlagsPoller.setPaused(false)
		c.featureFlagsPoller.start()
	}
}

// Disable does nothing: the client is already disabled.
func (c *noopClient) Disable() {}

// Enable does nothing: a client without a valid project API key stays disabled.
func (c *noopClient) Enable() {}
