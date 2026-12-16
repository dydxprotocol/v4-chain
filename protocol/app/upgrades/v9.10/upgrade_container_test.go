//go:build all || container_test

package v_9_10_test

import (
	"testing"

	v_9_10 "github.com/dydxprotocol/v4-chain/protocol/app/upgrades/v9.10"
	"github.com/dydxprotocol/v4-chain/protocol/testing/containertest"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	"github.com/stretchr/testify/require"
)

// The v9.10 handler migrates no state, so this only checks that the chain applies the upgrade
// and keeps producing blocks.
func TestStateUpgrade(t *testing.T) {
	testnet, err := containertest.NewTestnetWithPreupgradeGenesis()
	require.NoError(t, err, "failed to create testnet - is docker daemon running?")
	err = testnet.Start()
	require.NoError(t, err)
	defer testnet.MustCleanUp()
	node := testnet.Nodes["alice"]
	nodeAddress := constants.AliceAccAddress.String()

	err = containertest.UpgradeTestnet(nodeAddress, t, node, v_9_10.UpgradeName)
	require.NoError(t, err)

	require.NoError(t, node.Wait(1))
}
