package posthog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSuperPropertiesMergeOverDefaultEventProperties(t *testing.T) {
	legacy := Properties{"environment": "staging", "region": "us"}
	super := Properties{"environment": "production"}

	c := makeConfig(Config{DefaultEventProperties: legacy, SuperProperties: super})

	require.Equal(t, Properties{"environment": "production", "region": "us"}, c.DefaultEventProperties)
	require.Equal(t, Properties{"environment": "staging", "region": "us"}, legacy)
	require.Equal(t, Properties{"environment": "production"}, super)
}

func TestSuperPropertiesReachCapturedEvents(t *testing.T) {
	var got Properties
	client, err := NewWithConfig("phc_test", Config{
		SuperProperties: Properties{"environment": "production", "region": "us"},
		BeforeSend: func(msg Message) Message {
			got = msg.(Capture).Properties
			return nil
		},
	})
	require.NoError(t, err)
	defer client.Close()

	require.NoError(t, client.Enqueue(Capture{DistinctId: "u1", Event: "e", Properties: Properties{"region": "eu"}}))
	require.NoError(t, client.Close())

	require.Equal(t, "production", got["environment"])
	require.Equal(t, "eu", got["region"])
}

func TestSuperOptionsMergeOverDefaultEventOptions(t *testing.T) {
	legacy := Options{"cookieless_mode": true, "disable_skew_correction": true, "product_tour_id": "old"}
	super := Options{"cookieless_mode": false, "disable_skew_correction": nil}

	c := makeConfig(Config{DefaultEventOptions: legacy, SuperOptions: super})

	require.Equal(t, Options{"cookieless_mode": false, "disable_skew_correction": true, "product_tour_id": "old"}, c.DefaultEventOptions)
	require.Equal(t, Options{"cookieless_mode": true, "disable_skew_correction": true, "product_tour_id": "old"}, legacy)
	require.Equal(t, Options{"cookieless_mode": false, "disable_skew_correction": nil}, super)
}

func TestSuperOptionsReachCapturedEvents(t *testing.T) {
	var got Options
	client, err := NewWithConfig("phc_test", Config{
		SuperOptions: Options{"cookieless_mode": true, "disable_skew_correction": true},
		BeforeSend: func(msg Message) Message {
			got = msg.(Capture).Options
			return nil
		},
	})
	require.NoError(t, err)
	defer client.Close()

	require.NoError(t, client.Enqueue(Capture{DistinctId: "u1", Event: "e", Options: Options{"cookieless_mode": false}}))
	require.NoError(t, client.Close())

	require.Equal(t, false, got["cookieless_mode"])
	require.Equal(t, true, got["disable_skew_correction"])
}

func TestSuperOptionsIsolatedFromCallerMutation(t *testing.T) {
	super := Options{"cookieless_mode": true}
	var got Options
	client, err := NewWithConfig("phc_test", Config{
		SuperOptions: super,
		BeforeSend: func(msg Message) Message {
			got = msg.(Capture).Options
			return nil
		},
	})
	require.NoError(t, err)
	defer client.Close()

	super["cookieless_mode"] = false
	super["disable_skew_correction"] = true

	require.NoError(t, client.Enqueue(Capture{DistinctId: "u1", Event: "e"}))
	require.NoError(t, client.Close())

	require.Equal(t, true, got["cookieless_mode"])
	require.NotContains(t, got, "disable_skew_correction")
}

func TestSuperPropertiesAndOptionsBoundaryCases(t *testing.T) {
	t.Run("empty SuperProperties falls back to DefaultEventProperties", func(t *testing.T) {
		c := makeConfig(Config{
			DefaultEventProperties: Properties{"environment": "staging"},
			SuperProperties:        Properties{},
		})
		require.Equal(t, Properties{"environment": "staging"}, c.DefaultEventProperties)
	})

	t.Run("nil in SuperProperties overrides DefaultEventProperties", func(t *testing.T) {
		c := makeConfig(Config{
			DefaultEventProperties: Properties{"environment": "staging"},
			SuperProperties:        Properties{"environment": nil},
		})
		val, exists := c.DefaultEventProperties["environment"]
		require.True(t, exists)
		require.Nil(t, val)
	})

	t.Run("empty SuperOptions falls back to DefaultEventOptions", func(t *testing.T) {
		c := makeConfig(Config{
			DefaultEventOptions: Options{"cookieless_mode": true},
			SuperOptions:        Options{},
		})
		require.Equal(t, Options{"cookieless_mode": true}, c.DefaultEventOptions)
	})

	t.Run("typed nil in SuperOptions falls back to DefaultEventOptions", func(t *testing.T) {
		var nilBool *bool
		c := makeConfig(Config{
			DefaultEventOptions: Options{"cookieless_mode": true},
			SuperOptions:        Options{"cookieless_mode": nilBool},
		})
		require.Equal(t, true, c.DefaultEventOptions["cookieless_mode"])
	})
}
