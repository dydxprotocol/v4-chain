package types

import "math"

const (
	// Effectively no cutoff: a referee's 30d taker volume cannot reach this.
	MaxReferee30dVolumeForAffiliateShareQuantums = uint64(math.MaxUint64)
)
