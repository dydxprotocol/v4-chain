//go:build recoverylock_test

package app_test

import (
	"testing"

	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	crisistypes "github.com/cosmos/cosmos-sdk/x/crisis/types"
	"github.com/stretchr/testify/require"

	"github.com/dydxprotocol/v4-chain/protocol/app/recoverylock"
	testapp "github.com/dydxprotocol/v4-chain/protocol/testutil/app"
)

func TestRecoveryLockCrisisInvariantFee(t *testing.T) {
	tApp := newLockApp(t, 2, farExpiry)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	msg := &crisistypes.MsgVerifyInvariant{
		Sender: listed.String(), InvariantModuleName: "bank", InvariantRoute: "total-supply",
	}
	raw := signedTx(t, ctx, tApp.App, cosigned(msg))
	payerBefore := bal(committed(tApp), tApp, feePayer)
	listedBefore := bal(committed(tApp), tApp, listed)
	_, results := deliverOnly(t, tApp, 3, raw)
	require.False(t, results[0].IsOK())
	require.Contains(t, results[0].Log, "unsupported")
	require.Equal(t, payerBefore, bal(committed(tApp), tApp, feePayer))
	require.Equal(t, listedBefore, bal(committed(tApp), tApp, listed))

	cached, _ := committed(tApp).WithBlockHeight(4).CacheContext()
	require.NoError(t, tApp.App.CrisisKeeper.ConstantFee.Set(cached, coins(1)[0]))
	collector := tApp.App.AccountKeeper.GetModuleAddress(authtypes.FeeCollectorName)
	collectorBefore := bal(cached, tApp, collector)
	_, err := tApp.App.CrisisKeeper.VerifyInvariant(cached, msg)
	require.ErrorIs(t, err, recoverylock.ErrLocked)
	require.Equal(t, listedBefore, bal(cached, tApp, listed))
	require.Equal(t, collectorBefore, bal(cached, tApp, collector))
}
