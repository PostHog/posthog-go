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
