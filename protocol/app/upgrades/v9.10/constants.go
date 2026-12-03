package v_9_10

import (
	store "cosmossdk.io/store/types"
	"github.com/dydxprotocol/v4-chain/protocol/app/upgrades"
)

// UpgradeName is the software upgrade plan name for a governance upgrade to
// the release with the recovery lock. A halt height binary swap needs no plan.
const (
	UpgradeName = "v9.10"
)

var Upgrade = upgrades.Upgrade{
	UpgradeName:   UpgradeName,
	StoreUpgrades: store.StoreUpgrades{},
}
