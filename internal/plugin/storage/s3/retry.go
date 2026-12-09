package s3

import (
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
)

// sdkRetryer builds the retryer for the S3 client: the one the SDK would
// pick from AWS_RETRY_MODE / AWS_MAX_ATTEMPTS, with two differences.
//
// No retry quota. The SDK's standard retryer holds 500 tokens shared by
// every request of the client and charges 5 per retry. Against a store
// that answers 503 often (Backblaze B2 does, on the HeadObject that
// precedes each chunk when it rejects If-None-Match), the quota runs
// dry after about 100 retries and every later request fails at once with
// "retry quota exceeded", which aborts the backup (#108). The quota
// exists to protect a service from retry storms; a backup that sleeps
// between attempts and has a per-request attempt limit does not need it.
// What bounds the retries is AWS_MAX_ATTEMPTS and the backoff.
//
// ServiceUnavailable is a throttle. B2 uses it, far more often than
// SlowDown, to say "too fast". Counted as a throttle, adaptive mode
// lowers its send rate instead of retrying at the same pace (the standard
// mode has no rate to lower and only backs off).
func sdkRetryer(mode aws.RetryMode, maxAttempts int) func() aws.Retryer {
	throttles := []retry.IsErrorThrottle{
		retry.ThrottleErrorCode{Codes: map[string]struct{}{"ServiceUnavailable": {}}},
	}
	standard := func(o *retry.StandardOptions) {
		if maxAttempts > 0 {
			o.MaxAttempts = maxAttempts
		}
		o.RateLimiter = ratelimit.None
		// Retryable by code too, not only through the HTTP 503 status.
		o.Retryables = append(append([]retry.IsErrorRetryable(nil), o.Retryables...),
			retry.RetryableErrorCode{Codes: map[string]struct{}{"ServiceUnavailable": {}}})
	}
	if mode == aws.RetryModeAdaptive {
		return func() aws.Retryer {
			return retry.NewAdaptiveMode(func(o *retry.AdaptiveModeOptions) {
				o.Throttles = append(append([]retry.IsErrorThrottle(nil), o.Throttles...), throttles...)
				o.StandardOptions = append(o.StandardOptions, standard)
			})
		}
	}
	return func() aws.Retryer { return retry.NewStandard(standard) }
}
