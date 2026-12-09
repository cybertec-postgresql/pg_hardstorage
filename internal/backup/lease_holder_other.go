//go:build !linux

package backup

// systemHolderProbe: without /proc there is no reliable way to prove a
// holder dead, so dead-holder takeover is disabled and stale leases
// lapse by TTL only (the historical behaviour).
func systemHolderProbe() holderProbe { return holderProbe{} }
