package s3

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	smithy "github.com/aws/smithy-go"
)

// #108: the SDK's default retry quota (500 tokens, 5 per retry) ran dry
// against a store that answers 503 often, and every later request then
// failed with "retry quota exceeded", aborting the backup.
func TestSDKRetryer_NeverRunsOutOfRetryQuota(t *testing.T) {
	err503 := &smithy.GenericAPIError{Code: "ServiceUnavailable", Message: "Service Unavailable", Fault: smithy.FaultServer}

	// The SDK's own default does run dry, so the test would catch a
	// regression to it.
	def := retry.NewStandard()
	var dry bool
	for i := 0; i < 200; i++ {
		if _, e := def.GetRetryToken(context.Background(), err503); e != nil {
			dry = true
			break
		}
	}
	if !dry {
		t.Fatal("test premise: the default retryer should run out of quota within 200 retries")
	}

	for name, mode := range map[string]aws.RetryMode{"standard": aws.RetryModeStandard, "adaptive": aws.RetryModeAdaptive} {
		t.Run(name, func(t *testing.T) {
			r := sdkRetryer(mode, 10)()
			for i := 0; i < 5000; i++ {
				if _, e := r.GetRetryToken(context.Background(), err503); e != nil {
					t.Fatalf("retry %d refused: %v", i, e)
				}
			}
			if r.MaxAttempts() != 10 {
				t.Errorf("MaxAttempts = %d, want 10 (AWS_MAX_ATTEMPTS)", r.MaxAttempts())
			}
			if !r.IsErrorRetryable(err503) {
				t.Error("ServiceUnavailable must stay retryable")
			}
		})
	}
}

func TestSDKRetryer_ZeroKeepsSDKDefaultAttempts(t *testing.T) {
	if got, want := sdkRetryer(aws.RetryModeStandard, 0)().MaxAttempts(), retry.NewStandard().MaxAttempts(); got != want {
		t.Errorf("MaxAttempts = %d, want the SDK default %d", got, want)
	}
}
