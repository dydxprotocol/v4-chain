package types

import (
	"crypto/sha256"
	"fmt"
	"time"
)

// DefaultGenesis returns the default blocktime genesis state.
func DefaultGenesis() *GenesisState {
	return &GenesisState{
		Params: DowntimeParams{
			Durations: []time.Duration{
				5 * time.Minute,
				30 * time.Minute,
			},
		},
	}
}

// Validate performs basic genesis state validation returning an error upon any
// failure.
func (gs GenesisState) Validate() error {
	if err := gs.Params.Validate(); err != nil {
		return err
	}

	if size := len(gs.RecoveryLockActivation); size != 0 && size != sha256.Size {
		return fmt.Errorf("recovery lock activation must be empty or %d bytes", sha256.Size)
	}

	return nil
}
