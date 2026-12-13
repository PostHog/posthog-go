package posthog_test

import (
	"log"

	"github.com/posthog/posthog-go/v2"
)

// Local evaluation on Kubernetes without a long-lived key. The pod mounts a
// projected service account token issued for the audience
// https://us.posthog.com, and a workload trust policy in project 12345 matches
// the pod's service account.
func ExampleWorkloadIdentity() {
	client, err := posthog.NewWithConfig("phc_...", posthog.Config{
		Endpoint: "https://us.i.posthog.com",
		WorkloadIdentity: &posthog.WorkloadIdentity{
			ProjectID:    12345,
			SubjectToken: posthog.FileSubjectToken("/var/run/secrets/posthog/token"),
			OnExchange: func(event posthog.WorkloadExchangeEvent) {
				if event.Err != nil {
					log.Printf("workload token exchange failed (%s), next retry at %s", event.Err.Code, event.NextRetry)
				}
			},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()
}
