package recoverylock

import (
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec/address"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"
)

// TestReleaseManifestDecisions: the committed list and recovery address with
// release values, validated with the release rules (no test override, no
// test values), give a lock that refuses a listed wallet's send elsewhere
// from the activation height on (in DeliverTx at that height, in CheckTx
// after the block before it) and allows it before. A send to the recovery
// address and an unlisted sender are allowed throughout.
func TestReleaseManifestDecisions(t *testing.T) {
	ac := address.NewBech32Codec("dydx")
	cfg, p, err := parseConfig(listedFile, fill(t), ac, nil, false)
	require.NoError(t, err)
	l := New(cfg, testCodec(t), ac, fakeDistr{withdraw: map[string]sdk.AccAddress{}}, func() int64 { return 0 }, nil)
	require.NotNil(t, l)

	first := strings.SplitN(string(listedFile), "\n", 2)[0]
	coins := sdk.NewCoins(sdk.NewCoin("adydx", sdkmath.NewInt(1)))
	elsewhere := &banktypes.MsgSend{FromAddress: first, ToAddress: str(t, other), Amount: coins}
	toRecovery := &banktypes.MsgSend{FromAddress: first, ToAddress: p.RecoveryAddress, Amount: coins}
	unlisted := &banktypes.MsgSend{FromAddress: str(t, other), ToAddress: str(t, other), Amount: coins}
	const at = testActivationHeight
	for _, tc := range []struct {
		name   string
		ctx    sdk.Context
		active bool
	}{
		{"deliver before activation", ctxAt(at-1, testActivationTime-1, false), false},
		{"deliver at activation", ctxAt(at, testActivationTime, false), true},
		{"checkTx after the block before activation", ctxAt(at-1, testActivationTime-1, true), true},
		{"checkTx two blocks before activation", ctxAt(at-2, testActivationTime-2, true), false},
		{"deliver at expiry", ctxAt(at+1, p.ExpiryTime, false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.active, l.active(tc.ctx))
			if !tc.active {
				return
			}
			involved, err := l.checkMsg(tc.ctx, elsewhere, 0)
			require.True(t, involved)
			require.ErrorIs(t, err, ErrLocked)
			involved, err = l.checkMsg(tc.ctx, toRecovery, 0)
			require.True(t, involved)
			require.NoError(t, err)
			involved, err = l.checkMsg(tc.ctx, unlisted, 0)
			require.False(t, involved)
			require.NoError(t, err)
		})
	}
	require.Nil(t, MustConfig("localnet", ac, nil, nil))
}
