//go:build recoverylock_test

package app_test

import (
	"maps"
	"math/big"
	"slices"
	"testing"
	"time"

	abcitypes "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	"github.com/dydxprotocol/v4-chain/protocol/app/recoverylock"
	testapp "github.com/dydxprotocol/v4-chain/protocol/testutil/app"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	clobtypes "github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
	satypes "github.com/dydxprotocol/v4-chain/protocol/x/subaccounts/types"
)

// recheck runs CheckTx in recheck mode on the main app instance only, as a
// node does for transactions that stay in its mempool after a commit.
func recheck(tApp *testapp.TestApp, tx []byte) *abcitypes.ResponseCheckTx {
	res, err := tApp.App.CheckTx(&abcitypes.RequestCheckTx{Tx: tx, Type: abcitypes.CheckTxType_Recheck})
	if err != nil {
		return &abcitypes.ResponseCheckTx{Code: 1, Log: err.Error()}
	}
	return res
}

// admit runs CheckTx on the main app instance only, so the transaction is
// admitted without entering the test mempool that feeds the next proposal.
func admit(tApp *testapp.TestApp, tx []byte) *abcitypes.ResponseCheckTx {
	res, err := tApp.App.CheckTx(&abcitypes.RequestCheckTx{Tx: tx, Type: abcitypes.CheckTxType_New})
	if err != nil {
		return &abcitypes.ResponseCheckTx{Code: 1, Log: err.Error()}
	}
	return res
}

func requireLockedErr(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, recoverylock.ErrLocked)
}

// deliverAt delivers txs in a block at height and blockTime without CheckTx.
func deliverAt(
	t *testing.T,
	tApp *testapp.TestApp,
	height uint32,
	blockTime time.Time,
	txs ...[]byte,
) (sdk.Context, []*abcitypes.ExecTxResult) {
	t.Helper()
	var results []*abcitypes.ExecTxResult
	ctx := tApp.AdvanceToBlock(height, testapp.AdvanceToBlockOptions{
		BlockTime:          blockTime,
		DeliverTxsOverride: txs,
		ValidateFinalizeBlock: func(
			_ sdk.Context, _ abcitypes.RequestFinalizeBlock, resp abcitypes.ResponseFinalizeBlock,
		) bool {
			results = resp.TxResults
			return false
		},
	})
	require.Len(t, results, len(txs))
	return ctx, results
}

// committed returns a context on the last committed state, without the
// optimistic matches of the check state.
func committed(tApp *testapp.TestApp) sdk.Context {
	return tApp.App.NewUncachedContext(false, cmtproto.Header{})
}

func perpQuantums(ctx sdk.Context, tApp *testapp.TestApp, id satypes.SubaccountId) *big.Int {
	s := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, id)
	if len(s.PerpetualPositions) == 0 {
		return big.NewInt(0)
	}
	return s.PerpetualPositions[0].GetBigQuantums()
}

func queuedPlacements(ctx sdk.Context, tApp *testapp.TestApp) map[clobtypes.OrderId]bool {
	ops, _ := tApp.App.ClobKeeper.MemClob.GetOperationsToReplay(ctx)
	out := map[clobtypes.OrderId]bool{}
	for _, op := range ops {
		if p := op.GetShortTermOrderPlacement(); p != nil {
			out[p.Order.OrderId] = true
		}
	}
	return out
}

func proposedOperations(t *testing.T, tApp *testapp.TestApp, tx []byte) *clobtypes.MsgProposedOperations {
	t.Helper()
	decoded, err := tApp.App.TxConfig().TxDecoder()(tx)
	require.NoError(t, err)
	msgs := decoded.GetMsgs()
	require.Len(t, msgs, 1)
	ops, ok := msgs[0].(*clobtypes.MsgProposedOperations)
	require.True(t, ok, "the first proposal transaction carries the operations")
	return ops
}

// TestRecoveryLockRetainedPlacementReplay: short-term placements admitted
// before activation and still in the operations queue when the lock
// activates (the last block before activation carried no operations) are
// replayed on the check state only when their transaction meets the lock
// policy. The unauthorized close of the listed wallet and an unlisted order
// whose transaction names the listed wallet as fee payer are dropped; the
// co-signed close and an independent unlisted fill are replayed, proposed and
// settled. Recheck of the dropped placement is refused and changes nothing.
func TestRecoveryLockRetainedPlacementReplay(t *testing.T) {
	tApp := newLockAppWith(t, 4, farExpiry, closeGenesis)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})

	daveBid := clobtypes.Order{
		OrderId:      clobtypes.OrderId{SubaccountId: constants.Dave_Num0, ClientId: 30, ClobPairId: 0},
		Side:         clobtypes.Order_SIDE_BUY,
		Quantums:     160_000_000,
		Subticks:     50_000_000_000,
		GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 20},
	}
	half := func(clientID uint32) clobtypes.Order {
		o := aliceClose
		o.OrderId.ClientId = clientID
		o.Quantums = 50_000_000
		return o
	}
	unauthorized, authorized := half(31), half(32)
	carlSell := clobtypes.Order{
		OrderId:      clobtypes.OrderId{SubaccountId: constants.Carl_Num0, ClientId: 33, ClobPairId: 0},
		Side:         clobtypes.Order_SIDE_SELL,
		Quantums:     50_000_000,
		Subticks:     50_000_000_000,
		GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 20},
		TimeInForce:  clobtypes.Order_TIME_IN_FORCE_IOC,
	}
	carlListedPayer := carlSell
	carlListedPayer.OrderId.ClientId = 34
	carlListedPayer.Quantums = 10_000_000

	// CheckTx after block 2 evaluates height 3: the lock is not active yet.
	res := placeOrder(t, ctx, tApp, daveBid)
	require.True(t, res.IsOK(), res.Log)
	unauthorizedTx := signedTx(t, ctx, tApp.App, txOpts{
		msgs: []sdk.Msg{clobtypes.NewMsgPlaceOrder(unauthorized)}, signers: []sdk.AccAddress{listed}})
	res = checkTx(tApp, unauthorizedTx)
	require.True(t, res.IsOK(), res.Log)
	res = checkTx(tApp, signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{clobtypes.NewMsgPlaceOrder(authorized)},
		payer: feePayer, signers: []sdk.AccAddress{listed, feePayer}}))
	require.True(t, res.IsOK(), res.Log)
	res = placeOrder(t, ctx, tApp, carlSell)
	require.True(t, res.IsOK(), res.Log)
	listedPayerTx := signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{clobtypes.NewMsgPlaceOrder(carlListedPayer)},
		payer: listed, signers: []sdk.AccAddress{recovery, listed}})
	res = checkTx(tApp, listedPayerTx)
	require.True(t, res.IsOK(), res.Log)
	queued := queuedPlacements(ctx, tApp)
	for _, o := range []clobtypes.Order{daveBid, unauthorized, authorized, carlSell, carlListedPayer} {
		require.True(t, queued[o.OrderId], "queued before activation: %v", o.OrderId)
	}

	// Block 3 commits without the queued operations, so all placements stay
	// in the queue and are replayed after it, when CheckTx evaluates height 4.
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{DeliverTxsOverride: [][]byte{
		constants.ValidEmptyMsgProposedOperationsTxBytes, constants.EmptyMsgAddPremiumVotesTxBytes,
	}})
	require.Equal(t, big.NewInt(100_000_000), perpQuantums(committed(tApp), tApp, constants.Alice_Num0))
	// Optimistic matching on the check state saw only the co-signed close.
	require.Equal(t, big.NewInt(50_000_000), perpQuantums(ctx, tApp, constants.Alice_Num0))
	queued = queuedPlacements(ctx, tApp)
	require.False(t, queued[unauthorized.OrderId], "the unauthorized close is not replayed")
	require.False(t, queued[carlListedPayer.OrderId], "a placement paid by a listed wallet is not replayed")
	require.True(t, queued[authorized.OrderId], "the co-signed close is replayed")
	require.True(t, queued[carlSell.OrderId], "the unlisted fill is replayed")

	// Recheck of the dropped placement is refused and does not place it again.
	rec := recheck(tApp, unauthorizedTx)
	requireLocked(t, rec.Codespace, rec.Code, rec.Log)
	rec = recheck(tApp, listedPayerTx)
	requireLocked(t, rec.Codespace, rec.Code, rec.Log)
	require.Equal(t, queued, queuedPlacements(ctx, tApp))
	require.Equal(t, big.NewInt(50_000_000), perpQuantums(ctx, tApp, constants.Alice_Num0))

	// The proposal of block 4 carries the replayed operations and settles them.
	tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{})
	state := committed(tApp)
	require.Equal(t, big.NewInt(50_000_000), perpQuantums(state, tApp, constants.Alice_Num0))
	require.Equal(t, big.NewInt(100_000_000), perpQuantums(state, tApp, constants.Dave_Num0))
	require.Equal(t, big.NewInt(-150_000_000), perpQuantums(state, tApp, constants.Carl_Num0))
}

// TestRecoveryLockReplayMalformedFeeGranter: the clob ante branch never reads
// the fee granter, so a short-term placement whose fee granter is not an
// address is admitted before activation. When the lock activates with that
// placement still in the operations queue, the replay applies the lock policy
// to it. The policy does not panic on the granter, so that placement and
// every operation queued after it are replayed, proposed and settled. With a
// listed signer the same granter is refused as a fee grant.
func TestRecoveryLockReplayMalformedFeeGranter(t *testing.T) {
	tApp := newLockAppWith(t, 4, farExpiry, closeGenesis)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	const malformed = "not-an-address"

	bid := func(clientID uint32) clobtypes.Order {
		return clobtypes.Order{
			OrderId:      clobtypes.OrderId{SubaccountId: constants.Dave_Num0, ClientId: clientID, ClobPairId: 0},
			Side:         clobtypes.Order_SIDE_BUY,
			Quantums:     10_000_000,
			Subticks:     50_000_000_000,
			GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 20},
		}
	}
	sell := func(clientID uint32) clobtypes.Order {
		o := bid(clientID)
		o.OrderId.SubaccountId = constants.Carl_Num0
		o.Side = clobtypes.Order_SIDE_SELL
		o.TimeInForce = clobtypes.Order_TIME_IN_FORCE_IOC
		return o
	}
	malformedBid, firstSell, laterBid, laterSell := bid(60), sell(61), bid(62), sell(63)

	// CheckTx after block 2 evaluates height 3: the lock is not active yet.
	// Each sell matches the bid before it, which puts all four placements
	// into the operations queue, the malformed one first.
	res := checkTx(tApp, signedTx(t, ctx, tApp.App, txOpts{
		msgs:       []sdk.Msg{clobtypes.NewMsgPlaceOrder(malformedBid)},
		signers:    []sdk.AccAddress{attacker},
		rawGranter: malformed,
	}))
	require.True(t, res.IsOK(), res.Log)
	for _, o := range []clobtypes.Order{firstSell, laterBid, laterSell} {
		res = placeOrder(t, ctx, tApp, o)
		require.True(t, res.IsOK(), res.Log)
	}
	all := []clobtypes.Order{malformedBid, firstSell, laterBid, laterSell}
	queued := queuedPlacements(ctx, tApp)
	for _, o := range all {
		require.True(t, queued[o.OrderId], "queued before activation: %v", o.OrderId)
	}

	// Block 3 commits without the queued operations, so all placements stay
	// in the queue and are replayed after it, when CheckTx evaluates height 4.
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{DeliverTxsOverride: [][]byte{
		constants.ValidEmptyMsgProposedOperationsTxBytes, constants.EmptyMsgAddPremiumVotesTxBytes,
	}})
	require.Equal(t, big.NewInt(0), perpQuantums(committed(tApp), tApp, constants.Dave_Num0))
	queued = queuedPlacements(ctx, tApp)
	for _, o := range all {
		require.True(t, queued[o.OrderId], "replayed with the lock active: %v", o.OrderId)
	}

	// A listed signer's close with the same granter is refused.
	closing := cosigned(clobtypes.NewMsgPlaceOrder(aliceClose))
	closing.rawGranter = malformed
	res = checkTx(tApp, signedTx(t, ctx, tApp.App, closing))
	requireLocked(t, res.Codespace, res.Code, res.Log)

	// The proposal of block 4 carries the replayed operations and settles them.
	tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{})
	require.Equal(t, big.NewInt(20_000_000), perpQuantums(committed(tApp), tApp, constants.Dave_Num0))
	require.Equal(t, big.NewInt(100_000_000), perpQuantums(committed(tApp), tApp, constants.Alice_Num0))
}

// TestRecoveryLockProposalRefusalFallback: a placement in the operations
// queue that the lock refuses at the proposal's operations validation makes
// the proposer propose an empty operations transaction instead of failing the
// proposal. The proposal keeps its fixed layout, passes ProcessProposal and
// includes an eligible ordinary transaction. The normal queue path with a
// co-signed close then proposes and settles the operations.
func TestRecoveryLockProposalRefusalFallback(t *testing.T) {
	tApp := newLockAppWith(t, 3, farExpiry, closeGenesis)
	// CheckTx after block 2 evaluates height 3: the lock is active.
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})

	ordinary := signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{&banktypes.MsgSend{
		FromAddress: attacker.String(), ToAddress: recovery.String(), Amount: coins(1000)}},
		signers: []sdk.AccAddress{attacker}})
	res := checkTx(tApp, ordinary)
	require.True(t, res.IsOK(), res.Log)
	daveBid := constants.LongTermOrder_Dave_Num0_Id0_Clob0_Buy1BTC_Price50000_GTBT10
	daveBid.GoodTilOneof = &clobtypes.Order_GoodTilBlockTime{GoodTilBlockTime: 100}
	res = placeOrder(t, ctx, tApp, daveBid)
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
	recoveryBefore := bal(ctx, tApp, recovery)

	// Put a close placement without the fee payer's signature into the
	// queue directly, as a placement admitted under other rules would be.
	unauthorized := signedTx(t, ctx, tApp.App, txOpts{
		msgs: []sdk.Msg{clobtypes.NewMsgPlaceOrder(aliceClose)}, signers: []sdk.AccAddress{listed}})
	_, _, err := tApp.App.ClobKeeper.PlaceShortTermOrder(
		ctx.WithTxBytes(unauthorized), clobtypes.NewMsgPlaceOrder(aliceClose))
	require.NoError(t, err)
	require.True(t, queuedPlacements(ctx, tApp)[aliceClose.OrderId])
	res = checkTx(tApp, ordinary2(t, ctx, tApp))
	require.True(t, res.IsOK(), res.Log)

	var prepared, processed bool
	ctx = tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{
		ValidateRespPrepare: func(_ sdk.Context, resp abcitypes.ResponsePrepareProposal) bool {
			prepared = true
			require.GreaterOrEqual(t, len(resp.Txs), 3, "fixed layout")
			ops := proposedOperations(t, tApp, resp.Txs[0])
			require.Empty(t, ops.OperationsQueue, "the refused queue is not proposed")
			return false
		},
		ValidateRespProcess: func(_ sdk.Context, resp abcitypes.ResponseProcessProposal) bool {
			processed = true
			require.True(t, resp.IsAccepted())
			return false
		},
	})
	require.True(t, prepared && processed)
	require.Equal(t, recoveryBefore.AddRaw(2000), bal(ctx, tApp, recovery), "the ordinary transaction is included")
	require.Equal(t, big.NewInt(100_000_000), perpQuantums(committed(tApp), tApp, constants.Alice_Num0))
	require.False(t, queuedPlacements(ctx, tApp)[aliceClose.OrderId], "the refused placement is not replayed")

	// Normal queue path: the co-signed close is proposed and settles.
	cosigned := aliceClose
	cosigned.OrderId.ClientId = 40
	res = checkTx(tApp, signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{clobtypes.NewMsgPlaceOrder(cosigned)},
		payer: feePayer, signers: []sdk.AccAddress{listed, feePayer}}))
	require.True(t, res.IsOK(), res.Log)
	tApp.AdvanceToBlock(5, testapp.AdvanceToBlockOptions{
		ValidateRespPrepare: func(_ sdk.Context, resp abcitypes.ResponsePrepareProposal) bool {
			require.NotEmpty(t, proposedOperations(t, tApp, resp.Txs[0]).OperationsQueue)
			return false
		},
	})
	require.Equal(t, big.NewInt(0), perpQuantums(committed(tApp), tApp, constants.Alice_Num0))
	require.Equal(t, big.NewInt(100_000_000), perpQuantums(committed(tApp), tApp, constants.Dave_Num0))
}

// ordinary2 is a second ordinary unlisted transaction for the next block.
func ordinary2(t *testing.T, ctx sdk.Context, tApp *testapp.TestApp) []byte {
	return signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{&banktypes.MsgSend{
		FromAddress: attacker.String(), ToAddress: recovery.String(), Amount: coins(2000)}},
		signers: []sdk.AccAddress{attacker}})
}

// TestRecoveryLockWindowAcrossModes: listed direct sends in CheckTx,
// simulation, Recheck and DeliverTx across activation and expiry, and the
// CheckTx verdict of a node that restarts after the block at expiry
// committed: it matches a node that kept running. Unlisted sends pass
// throughout.
func TestRecoveryLockWindowAcrossModes(t *testing.T) {
	expiry := time.Unix(10_000, 0)
	tApp := newLockApp(t, 4, expiry.Unix())
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{BlockTime: time.Unix(1_000, 0)})
	toAttacker := func(ctx sdk.Context, n int64) []byte {
		return signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{&banktypes.MsgSend{
			FromAddress: listed.String(), ToAddress: attacker.String(), Amount: coins(n)}},
			signers: []sdk.AccAddress{listed}})
	}
	toRecovery := func(ctx sdk.Context, n int64) []byte {
		return signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{&banktypes.MsgSend{
			FromAddress: listed.String(), ToAddress: recovery.String(), Amount: coins(n)}},
			payer: feePayer, signers: []sdk.AccAddress{listed, feePayer}})
	}
	unlisted := func(ctx sdk.Context, n int64) []byte {
		return signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{&banktypes.MsgSend{
			FromAddress: attacker.String(), ToAddress: attacker.String(), Amount: coins(n)}},
			signers: []sdk.AccAddress{attacker}})
	}

	// Before activation (CheckTx evaluates height 3) everything passes.
	early := toAttacker(ctx, 7)
	require.True(t, admit(tApp, early).IsOK())
	_, _, err := tApp.App.Simulate(toAttacker(ctx, 7))
	require.NoError(t, err)
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})

	// Active (CheckTx evaluates height 4).
	rec := recheck(tApp, early)
	requireLocked(t, rec.Codespace, rec.Code, rec.Log)
	res := checkTx(tApp, toAttacker(ctx, 7))
	requireLocked(t, res.Codespace, res.Code, res.Log)
	_, _, err = tApp.App.Simulate(toAttacker(ctx, 7))
	requireLockedErr(t, err)
	listedBefore, recoveryBefore := bal(ctx, tApp, listed), bal(ctx, tApp, recovery)
	_, _, err = tApp.App.Simulate(toRecovery(ctx, 1000))
	require.NoError(t, err)
	_, _, err = tApp.App.Simulate(unlisted(ctx, 1))
	require.NoError(t, err)
	require.Equal(t, listedBefore, bal(ctx, tApp, listed), "simulation changes nothing")
	require.Equal(t, recoveryBefore, bal(ctx, tApp, recovery), "simulation changes nothing")
	// The allowed send is admitted, kept in the mempool over block 4 and
	// rechecked after it, then delivered with a refused and an unlisted send.
	allowed := toRecovery(ctx, 1000)
	require.True(t, admit(tApp, allowed).IsOK())
	refusedSend, control := toAttacker(ctx, 7), unlisted(ctx, 1)
	ctx = tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{})
	rec = recheck(tApp, allowed)
	require.True(t, rec.IsOK(), rec.Log)
	attackerBefore := bal(ctx, tApp, attacker)
	ctx, results := deliverAt(t, tApp, 5, time.Time{}, allowed, refusedSend, control)
	require.True(t, results[0].IsOK(), results[0].Log)
	requireLocked(t, results[1].Codespace, results[1].Code, results[1].Log)
	require.True(t, results[2].IsOK(), results[2].Log)
	require.Equal(t, recoveryBefore.AddRaw(1000), bal(ctx, tApp, recovery))
	require.Equal(t, attackerBefore, bal(ctx, tApp, attacker))

	// The last committed block is before expiry: CheckTx keeps the lock,
	// while a block whose header time is at expiry executes without it.
	ctx = tApp.AdvanceToBlock(6, testapp.AdvanceToBlockOptions{BlockTime: expiry.Add(-time.Second)})
	res = checkTx(tApp, toAttacker(ctx, 7))
	requireLocked(t, res.Codespace, res.Code, res.Log)
	ctx, results = deliverAt(t, tApp, 7, expiry, toAttacker(ctx, 7))
	require.True(t, results[0].IsOK(), results[0].Log)
	require.Equal(t, attackerBefore.AddRaw(7), bal(ctx, tApp, attacker))

	// After the block at expiry committed, a running node and a node that
	// restarted from the same database give the same verdict.
	after, control := toAttacker(ctx, 7), unlisted(ctx, 1)
	require.True(t, admit(tApp, after).IsOK())
	require.True(t, admit(tApp, control).IsOK())
	restarted := tApp.RestartCrashingApp()
	restartedRes, err := restarted.CheckTx(&abcitypes.RequestCheckTx{Tx: after, Type: abcitypes.CheckTxType_New})
	require.NoError(t, err)
	require.True(t, restartedRes.IsOK(), restartedRes.Log)
	// Without a header the SDK verifies signatures with account number 0
	// (its genesis rule), which only the listed wallet has here: the
	// unlisted send is refused by that native check, never by the lock.
	restartedRes, err = restarted.CheckTx(&abcitypes.RequestCheckTx{Tx: control, Type: abcitypes.CheckTxType_New})
	require.NoError(t, err)
	require.NotEqual(t, recoverylock.ErrLocked.Codespace(), restartedRes.Codespace, restartedRes.Log)
	require.Equal(t, uint64(0), tApp.App.AccountKeeper.GetAccount(ctx, listed).GetAccountNumber())
}

// TestRecoveryLockAuthzAnteAndDispatch: MsgExec with a listed signer at any
// depth is refused in CheckTx, simulation, Recheck and DeliverTx before any
// fee or sequence change, including a fee payer executing a grant of the
// listed wallet whose direct message the rules would allow. A node without
// the lock would execute that transaction, so its result in a block tells the
// two binaries apart. The guarded router refuses listed signers on its own
// and fresh double nesting fails the app's nested message gate. An unlisted
// grant still executes.
func TestRecoveryLockAuthzAnteAndDispatch(t *testing.T) {
	tApp := newLockApp(t, 5, farExpiry)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	exp := time.Unix(farExpiry, 0)
	sendAuth := authz.NewGenericAuthorization(sdk.MsgTypeURL(&banktypes.MsgSend{}))
	grant := func(granter, grantee sdk.AccAddress) sdk.Msg {
		g, err := authz.NewMsgGrant(granter, grantee, sendAuth, &exp)
		require.NoError(t, err)
		return g
	}
	// Before activation: the listed wallet grants the fee payer and the
	// attacker, the attacker grants the listed wallet, the recovery address
	// grants the attacker (the unlisted control).
	for _, o := range []txOpts{
		{msgs: []sdk.Msg{grant(listed, feePayer), grant(listed, attacker)}, signers: []sdk.AccAddress{listed}},
		{msgs: []sdk.Msg{grant(attacker, listed)}, signers: []sdk.AccAddress{attacker}},
		{msgs: []sdk.Msg{grant(recovery, attacker)}, signers: []sdk.AccAddress{recovery}},
	} {
		res := checkTx(tApp, signedTx(t, ctx, tApp.App, o))
		require.True(t, res.IsOK(), res.Log)
	}
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})

	exec := func(grantee sdk.AccAddress, inner ...sdk.Msg) *authz.MsgExec {
		m := authz.NewMsgExec(grantee, inner)
		return &m
	}
	send := func(from, to sdk.AccAddress, n int64) *banktypes.MsgSend {
		return &banktypes.MsgSend{FromAddress: from.String(), ToAddress: to.String(), Amount: coins(n)}
	}
	refused := map[string]txOpts{
		"fee payer executes the listed wallet's send to the recovery address": {
			msgs: []sdk.Msg{exec(feePayer, send(listed, recovery, 5))}, signers: []sdk.AccAddress{feePayer}},
		"attacker executes the listed wallet's send": {
			msgs: []sdk.Msg{exec(attacker, send(listed, attacker, 5))}, signers: []sdk.AccAddress{attacker}},
		"listed grantee executes an unlisted send": {
			msgs: []sdk.Msg{exec(listed, send(attacker, listed, 5))}, payer: feePayer,
			signers: []sdk.AccAddress{listed, feePayer}},
	}
	// Admitted before activation (CheckTx evaluates height 4), so Recheck
	// sees the same bytes after activation.
	admitted := map[string][]byte{}
	for _, name := range sortedKeys(refused) {
		admitted[name] = signedTx(t, ctx, tApp.App, refused[name])
		require.True(t, admit(tApp, admitted[name]).IsOK(), name)
	}
	ctx = tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{})

	// Active: CheckTx evaluates height 5.
	height := uint32(5)
	for _, name := range sortedKeys(refused) {
		t.Run(name, func(t *testing.T) {
			rec := recheck(tApp, admitted[name])
			requireLocked(t, rec.Codespace, rec.Code, rec.Log)
			tx := signedTx(t, ctx, tApp.App, refused[name])
			res := checkTx(tApp, tx)
			requireLocked(t, res.Codespace, res.Code, res.Log)
			_, _, err := tApp.App.Simulate(tx)
			requireLockedErr(t, err)

			payer := refused[name].signers[len(refused[name].signers)-1]
			state := committed(tApp)
			seqBefore := tApp.App.AccountKeeper.GetAccount(state, payer).GetSequence()
			payerBefore, listedBefore := bal(state, tApp, payer), bal(state, tApp, listed)
			recoveryBefore, attackerBefore := bal(state, tApp, recovery), bal(state, tApp, attacker)
			var results []*abcitypes.ExecTxResult
			ctx, results = deliverOnly(t, tApp, height, tx)
			height++
			requireLocked(t, results[0].Codespace, results[0].Code, results[0].Log)
			state = committed(tApp)
			require.Equal(t, seqBefore, tApp.App.AccountKeeper.GetAccount(state, payer).GetSequence(), "no sequence use")
			require.Equal(t, payerBefore, bal(state, tApp, payer), "no fee")
			require.Equal(t, listedBefore, bal(state, tApp, listed))
			require.Equal(t, recoveryBefore, bal(state, tApp, recovery))
			require.Equal(t, attackerBefore, bal(state, tApp, attacker))
		})
	}

	// The guarded router refuses a listed signer at any depth on its own.
	router := recoverylock.Router{Inner: tApp.App.MsgServiceRouter(), L: tApp.App.RecoveryLock}
	routed := map[string]sdk.Msg{
		"direct":        send(listed, recovery, 5),
		"nested":        exec(feePayer, send(listed, recovery, 5)),
		"double nested": exec(feePayer, exec(attacker, send(listed, recovery, 5))),
	}
	for _, name := range sortedKeys(routed) {
		msg := routed[name]
		cached, _ := ctx.CacheContext()
		handler := router.Handler(msg)
		require.NotNil(t, handler, name)
		_, err := handler(cached, msg)
		require.ErrorIs(t, err, recoverylock.ErrLocked, name)
	}

	// Fresh double nesting fails the app's nested message gate for everyone.
	res := checkTx(tApp, signedTx(t, ctx, tApp.App, txOpts{
		msgs:    []sdk.Msg{exec(attacker, exec(attacker, send(recovery, attacker, 5)))},
		signers: []sdk.AccAddress{attacker}}))
	require.False(t, res.IsOK())
	require.NotEqual(t, recoverylock.ErrLocked.Codespace(), res.Codespace, res.Log)
	require.Contains(t, res.Log, "double-nested")

	// The unlisted grant executes in every mode.
	control := signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{exec(attacker, send(recovery, attacker, 5))},
		signers: []sdk.AccAddress{attacker}})
	_, _, err := tApp.App.Simulate(control)
	require.NoError(t, err)
	require.True(t, admit(tApp, control).IsOK())
	ctx = tApp.AdvanceToBlock(height, testapp.AdvanceToBlockOptions{})
	rec := recheck(tApp, control)
	require.True(t, rec.IsOK(), rec.Log)
	attackerBefore := bal(ctx, tApp, attacker)
	ctx, results := deliverOnly(t, tApp, height+1, control)
	require.True(t, results[0].IsOK(), results[0].Log)
	require.Equal(t, attackerBefore.AddRaw(5), bal(ctx, tApp, attacker))
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}
