package v_9_11_test

import (
	"testing"

	"cosmossdk.io/core/header"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	v_9_11 "github.com/dydxprotocol/v4-chain/protocol/app/upgrades/v9.11"
	testapp "github.com/dydxprotocol/v4-chain/protocol/testutil/app"
	"github.com/stretchr/testify/require"
)

// TestUpgradeHandlerV911 applies the v9.11 plan on the full app: it completes and
// leaves every module version unchanged.
func TestUpgradeHandlerV911(t *testing.T) {
	tApp := testapp.NewTestAppBuilder(t).Build()
	ctx := tApp.InitChain()
	// the upgrade keeper records the header height as the done height
	ctx = ctx.WithHeaderInfo(header.Info{Height: ctx.BlockHeight(), Time: ctx.BlockTime()})
	require.Positive(t, ctx.BlockHeight())
	keeper := tApp.App.UpgradeKeeper
	require.True(t, keeper.HasHandler(v_9_11.UpgradeName))

	before, err := keeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, before)

	plan := upgradetypes.Plan{Name: v_9_11.UpgradeName, Height: ctx.BlockHeight()}
	require.NoError(t, keeper.ApplyUpgrade(ctx, plan))

	after, err := keeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	done, err := keeper.GetDoneHeight(ctx, v_9_11.UpgradeName)
	require.NoError(t, err)
	require.Equal(t, ctx.BlockHeight(), done)
}
