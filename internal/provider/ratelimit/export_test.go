package ratelimit

import "time"

// NewKeyedBounded is NewKeyed with the key bound named, so that a test can reach the bound with
// three keys instead of DefaultMaxKeys.
func NewKeyedBounded(perMinute, burst, maxKeys int, now func() time.Time) (*Keyed, error) {
	return newKeyed(perMinute, burst, maxKeys, now)
}

// Held is how many buckets k holds.
func Held(k *Keyed) int { return k.held() }
