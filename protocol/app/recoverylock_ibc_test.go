//go:build recoverylock_test

package app_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	abcitypes "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/gogoproto/proto"
	icahosttypes "github.com/cosmos/ibc-go/v8/modules/apps/27-interchain-accounts/host/types"
	icatypes "github.com/cosmos/ibc-go/v8/modules/apps/27-interchain-accounts/types"
	ibctransfertypes "github.com/cosmos/ibc-go/v8/modules/apps/transfer/types"
	channeltypes "github.com/cosmos/ibc-go/v8/modules/core/04-channel/types"
	ibcexported "github.com/cosmos/ibc-go/v8/modules/core/exported"
	localhost "github.com/cosmos/ibc-go/v8/modules/light-clients/09-localhost"
	"github.com/stretchr/testify/require"

	"github.com/dydxprotocol/v4-chain/protocol/app/recoverylock"
	testapp "github.com/dydxprotocol/v4-chain/protocol/testutil/app"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	affiliatestypes "github.com/dydxprotocol/v4-chain/protocol/x/affiliates/types"
)

// patchModule edits the JSON genesis state of module, for modules the test
// app's typed genesis helper does not cover.
func patchModule(t testing.TB, g *types.GenesisDoc, module string, edit func(m map[string]any)) {
	t.Helper()
	var state map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(g.AppState, &state))
	var m map[string]any
	require.NoError(t, json.Unmarshal(state[module], &m))
	edit(m)
	b, err := json.Marshal(m)
	require.NoError(t, err)
	state[module] = b
	g.AppState, err = json.Marshal(state)
	require.NoError(t, err)
}

// protoJSON renders msg as generic JSON for patchModule.
func protoJSON(t testing.TB, msg proto.Message) any {
	t.Helper()
	b, err := constants.TestEncodingCfg.Codec.MarshalJSON(msg)
	require.NoError(t, err)
	var v any
	require.NoError(t, json.Unmarshal(b, &v))
	return v
}

// withAffiliateTiers sets the default affiliate tiers (the affiliate
// program is inactive without tiers).
func withAffiliateTiers(t testing.TB, g *types.GenesisDoc) {
	tiers := affiliatestypes.DefaultAffiliateTiers
	patchModule(t, g, "affiliates", func(m map[string]any) { m["affiliate_tiers"] = protoJSON(t, &tiers) })
}

// localhostGenesis allows the localhost client, so channels between two
// ports of the same chain can be opened and relayed in blocks.
func localhostGenesis(t *testing.T) func() types.GenesisDoc {
	return func() types.GenesisDoc {
		g := clobGenesis()
		patchModule(t, &g, "ibc", func(m map[string]any) {
			params := m["client_genesis"].(map[string]any)["params"].(map[string]any)
			params["allowed_clients"] = []string{ibcexported.Tendermint, ibcexported.Localhost}
		})
		return g
	}
}

// revisionHeight returns a packet whose timeout height is height n of
// revision 0. The tests take IBC client heights from this field: the height
// type is declared in the 02-client types package, which its legacy v1beta1
// gov proposal file marks deprecated as a whole.
func revisionHeight(n uint64) channeltypes.Packet {
	var p channeltypes.Packet
	p.TimeoutHeight.RevisionHeight = n
	return p
}

var (
	proofHeight = revisionHeight(1).TimeoutHeight
	zeroHeight  = revisionHeight(0).TimeoutHeight
)

// handshake returns the four messages that open a transfer channel pair
// (channelA, channelB) over the localhost connection, relayed by relayer.
func handshake(relayer sdk.AccAddress, channelA, channelB string) []sdk.Msg {
	r := relayer.String()
	hops := []string{ibcexported.LocalhostConnectionID}
	v := ibctransfertypes.Version
	return []sdk.Msg{
		channeltypes.NewMsgChannelOpenInit("transfer", v, channeltypes.UNORDERED, hops, "transfer", r),
		channeltypes.NewMsgChannelOpenTry("transfer", v, channeltypes.UNORDERED, hops, "transfer", channelA, v,
			localhost.SentinelProof, proofHeight, r),
		channeltypes.NewMsgChannelOpenAck("transfer", channelA, channelB, v, localhost.SentinelProof, proofHeight, r),
		channeltypes.NewMsgChannelOpenConfirm("transfer", channelB, localhost.SentinelProof, proofHeight, r),
	}
}

func transferPacket(
	seq uint64, srcChannel, dstChannel, denomPath string, amount int64, sender, receiver string, timeout uint64,
) channeltypes.Packet {
	data := ibctransfertypes.NewFungibleTokenPacketData(denomPath, sdkmath.NewInt(amount).String(), sender, receiver, "")
	return channeltypes.NewPacket(data.GetBytes(), seq, "transfer", srcChannel, "transfer", dstChannel,
		zeroHeight, timeout)
}

func ackFromEvents(t *testing.T, events []abcitypes.Event) []byte {
	t.Helper()
	for _, e := range events {
		if e.Type != channeltypes.EventTypeWriteAck {
			continue
		}
		for _, a := range e.Attributes {
			if a.Key == channeltypes.AttributeKeyAckHex {
				b, err := hex.DecodeString(a.Value)
				require.NoError(t, err)
				return b
			}
		}
	}
	t.Fatal("no acknowledgement written")
	return nil
}

// TestRecoveryLockIBCTransfer: a transfer channel pair over the localhost
// connection, relayed in blocks by an unlisted relayer. While the lock is
// active a listed wallet's escrow and voucher burn are refused at the wired
// transfer keeper with no packet, escrow or supply change; every credit to
// the listed wallet still lands: a voucher mint and a source-return receive
// (unescrow), an error acknowledgement refund and timeout refunds of native
// tokens and of vouchers for packets the wallet sent before activation. The
// channel handshake keeps its native outcome under the lock, and closing a
// transfer channel stays refused by the transfer module.
func TestRecoveryLockIBCTransfer(t *testing.T) {
	const activation = 7
	tApp := newLockAppWith(t, activation, farExpiry, localhostGenesis(t))
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	start := tApp.GetHeader().Time
	relayer := attacker
	deliver := func(height uint32, at time.Duration, txs ...txOpts) []*abcitypes.ExecTxResult {
		t.Helper()
		raw := make([][]byte, len(txs))
		for i, o := range txs {
			raw[i] = signedTx(t, ctx, tApp.App, o)
		}
		var results []*abcitypes.ExecTxResult
		ctx, results = deliverAt(t, tApp, height, start.Add(at), raw...)
		for i, r := range results {
			require.True(t, r.IsOK(), "block %d tx %d: %s", height, i, r.Log)
		}
		return results
	}
	relay := func(msgs ...sdk.Msg) txOpts { return txOpts{msgs: msgs, signers: []sdk.AccAddress{relayer}} }
	far := uint64(start.Add(time.Hour).UnixNano())
	short := uint64(start.Add(6 * time.Second).UnixNano())
	transfer := func(sender sdk.AccAddress, channel, denomOnChain string, amount int64, receiver string,
		timeout uint64) *ibctransfertypes.MsgTransfer {
		return ibctransfertypes.NewMsgTransfer("transfer", channel, sdk.NewCoin(denomOnChain, sdkmath.NewInt(amount)),
			sender.String(), receiver, zeroHeight, timeout, "")
	}
	recv := func(p channeltypes.Packet) sdk.Msg {
		return channeltypes.NewMsgRecvPacket(p, localhost.SentinelProof, proofHeight, relayer.String())
	}
	timeoutMsg := func(p channeltypes.Packet) sdk.Msg {
		return channeltypes.NewMsgTimeout(p, p.Sequence, localhost.SentinelProof, proofHeight, relayer.String())
	}
	channels := tApp.App.IBCKeeper.ChannelKeeper
	voucher := ibctransfertypes.ParseDenomTrace(ibctransfertypes.GetPrefixedDenom("transfer", "channel-1", denom))
	balance := func(a sdk.AccAddress, d string) sdkmath.Int {
		return tApp.App.BankKeeper.GetBalance(committed(tApp), a, d).Amount
	}

	// Block 3: channel-0 (A side) and channel-1 (B side).
	deliver(3, time.Second, relay(handshake(relayer, "channel-0", "channel-1")...))
	ch, found := channels.GetChannel(ctx, "transfer", "channel-1")
	require.True(t, found)
	require.Equal(t, channeltypes.OPEN, ch.State)
	// Block 4: Dave sends 1000 to Alice and 1000 to himself over channel-0.
	deliver(4, 2*time.Second, relay(transfer(relayer, "channel-0", denom, 1000, listed.String(), far),
		transfer(relayer, "channel-0", denom, 1000, relayer.String(), far)))
	// Block 5: Alice sends 100 to an invalid receiver (fails on receipt).
	deliver(5, 3*time.Second, txOpts{msgs: []sdk.Msg{transfer(listed, "channel-0", denom, 100, "invalid", far)},
		signers: []sdk.AccAddress{listed}})
	pD1 := transferPacket(1, "channel-0", "channel-1", denom, 1000, relayer.String(), listed.String(), far)
	pD2 := transferPacket(2, "channel-0", "channel-1", denom, 1000, relayer.String(), relayer.String(), far)
	pA := transferPacket(3, "channel-0", "channel-1", denom, 100, listed.String(), "invalid", far)
	// Block 6 (last before activation): Dave's packets are received; Alice
	// then sends 100 native over channel-0 and 100 vouchers back over
	// channel-1, both with a short timeout.
	deliver(6, 4*time.Second, relay(recv(pD1), recv(pD2)), txOpts{msgs: []sdk.Msg{
		transfer(listed, "channel-0", denom, 100, listed.String(), short),
		transfer(listed, "channel-1", voucher.IBCDenom(), 100, listed.String(), short),
	}, signers: []sdk.AccAddress{listed}})
	pB := transferPacket(4, "channel-0", "channel-1", denom, 100, listed.String(), listed.String(), short)
	pV := transferPacket(1, "channel-1", "channel-0", voucher.GetFullDenomPath(), 100, listed.String(),
		listed.String(), short)
	require.Equal(t, sdkmath.NewInt(900), balance(listed, voucher.IBCDenom()))

	// Active from block 7. The wired transfer keeper refuses the listed
	// wallet's escrow (native) and burn (voucher) with nothing changed.
	escrow := ibctransfertypes.GetEscrowAddress("transfer", "channel-0")
	for _, msg := range []*ibctransfertypes.MsgTransfer{
		transfer(listed, "channel-0", denom, 1, attacker.String(), far),
		transfer(listed, "channel-1", voucher.IBCDenom(), 1, attacker.String(), far),
	} {
		cached, _ := committed(tApp).WithBlockHeight(activation).CacheContext()
		seq, _ := channels.GetNextSequenceSend(cached, "transfer", msg.SourceChannel)
		listedBefore := tApp.App.BankKeeper.GetAllBalances(cached, listed)
		escrowBefore := tApp.App.BankKeeper.GetAllBalances(cached, escrow)
		supplyBefore := tApp.App.BankKeeper.GetSupply(cached, voucher.IBCDenom())
		_, err := tApp.App.TransferKeeper.Transfer(cached, msg)
		require.ErrorIs(t, err, recoverylock.ErrLocked, msg.SourceChannel)
		after, _ := channels.GetNextSequenceSend(cached, "transfer", msg.SourceChannel)
		require.Equal(t, seq, after, "no packet")
		require.Empty(t, channels.GetPacketCommitment(cached, "transfer", msg.SourceChannel, seq))
		require.Equal(t, listedBefore, tApp.App.BankKeeper.GetAllBalances(cached, listed))
		require.Equal(t, escrowBefore, tApp.App.BankKeeper.GetAllBalances(cached, escrow))
		require.Equal(t, supplyBefore, tApp.App.BankKeeper.GetSupply(cached, voucher.IBCDenom()))
	}

	// Block 7: Alice's failing packet is received (error acknowledgement);
	// Dave sends another 1000 to Alice and returns 500 vouchers to Alice.
	nativeStart := balance(listed, denom)
	results := deliver(activation, 5*time.Second, relay(recv(pA),
		transfer(relayer, "channel-0", denom, 1000, listed.String(), far),
		transfer(relayer, "channel-1", voucher.IBCDenom(), 500, listed.String(), far)))
	errAck := ackFromEvents(t, results[0].Events)
	var ack channeltypes.Acknowledgement
	require.NoError(t, ibctransfertypes.ModuleCdc.UnmarshalJSON(errAck, &ack))
	require.False(t, ack.Success())
	pD3 := transferPacket(5, "channel-0", "channel-1", denom, 1000, relayer.String(), listed.String(), far)
	pR := transferPacket(2, "channel-1", "channel-0", voucher.GetFullDenomPath(), 500, relayer.String(),
		listed.String(), far)

	// Block 8, after the short timeouts: every credit lands.
	vouchersStart := balance(listed, voucher.IBCDenom())
	deliver(activation+1, 10*time.Second,
		relay(channeltypes.NewMsgAcknowledgement(pA, errAck, localhost.SentinelProof, proofHeight, relayer.String())))
	require.Equal(t, nativeStart.AddRaw(100), balance(listed, denom), "error acknowledgement refund")
	deliver(activation+2, 11*time.Second, relay(timeoutMsg(pB)))
	require.Equal(t, nativeStart.AddRaw(200), balance(listed, denom), "timeout refund (unescrow)")
	deliver(activation+3, 12*time.Second, relay(timeoutMsg(pV)))
	require.Equal(t, vouchersStart.AddRaw(100), balance(listed, voucher.IBCDenom()), "timeout refund (voucher mint)")
	deliver(activation+4, 13*time.Second, relay(recv(pD3)))
	require.Equal(t, vouchersStart.AddRaw(1100), balance(listed, voucher.IBCDenom()), "voucher mint receive")
	deliver(activation+5, 14*time.Second, relay(recv(pR)))
	require.Equal(t, nativeStart.AddRaw(700), balance(listed, denom), "source-return receive (unescrow)")

	// Handshake callbacks under the lock and the native close refusal.
	deliver(activation+6, 15*time.Second, relay(handshake(relayer, "channel-2", "channel-3")...))
	for _, id := range []string{"channel-2", "channel-3"} {
		ch, found := channels.GetChannel(committed(tApp), "transfer", id)
		require.True(t, found)
		require.Equal(t, channeltypes.OPEN, ch.State)
	}
	var closeResults []*abcitypes.ExecTxResult
	ctx, closeResults = deliverAt(t, tApp, activation+7, start.Add(16*time.Second), signedTx(t, ctx, tApp.App,
		relay(channeltypes.NewMsgChannelCloseInit("transfer", "channel-2", relayer.String()))))
	require.False(t, closeResults[0].IsOK())
	require.NotEqual(t, recoverylock.ErrLocked.Codespace(), closeResults[0].Codespace, closeResults[0].Log)
	require.Contains(t, closeResults[0].Log, "user cannot close channel")
}

// TestRecoveryLockICAHost: the interchain accounts host module installed in
// the app, on a host channel, executes a packet for an unlisted registered
// interchain account and returns a success acknowledgement; for an
// interchain account in the list it returns an error acknowledgement and
// changes nothing, because the guarded router refuses listed signers. The
// host channel callbacks keep their native outcomes under the lock.
func TestRecoveryLockICAHost(t *testing.T) {
	listedICA := sdk.AccAddress(bytes.Repeat([]byte{0x51}, 20))
	unlistedICA := sdk.AccAddress(bytes.Repeat([]byte{0x52}, 20))
	tApp := newLockAppWith(t, 2, farExpiry, clobGenesis, listedICA.String())
	ctx := tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
	module, ok := tApp.App.IBCKeeper.Router.GetRoute(icatypes.HostPortID)
	require.True(t, ok)

	for i, ica := range []sdk.AccAddress{unlistedICA, listedICA} {
		c, _ := committed(tApp).WithBlockHeight(4).CacheContext()
		host := tApp.App.ICAHostKeeper
		host.SetParams(c, icahosttypes.NewParams(true, []string{"*"}))
		connection, port, channel := "connection-0", "icacontroller-owner", "channel-7"
		metadata := icatypes.Metadata{Version: icatypes.Version, ControllerConnectionId: connection,
			HostConnectionId: connection, Address: ica.String(), Encoding: icatypes.EncodingProtobuf,
			TxType: icatypes.TxTypeSDKMultiMsg}
		version := string(icatypes.ModuleCdc.MustMarshalJSON(&metadata))
		tApp.App.IBCKeeper.ChannelKeeper.SetChannel(c, icatypes.HostPortID, channel, channeltypes.NewChannel(
			channeltypes.OPEN, channeltypes.ORDERED, channeltypes.NewCounterparty(port, "channel-0"),
			[]string{connection}, version))
		host.SetActiveChannelID(c, connection, port, channel)
		host.SetInterchainAccountAddress(c, connection, port, ica.String())
		tApp.App.AccountKeeper.SetAccount(c, tApp.App.AccountKeeper.NewAccountWithAddress(c, ica))
		require.NoError(t, tApp.App.BankKeeper.SendCoins(c, attacker, ica, coins(1000)))

		payload, err := icatypes.SerializeCosmosTx(tApp.App.AppCodec(), []proto.Message{&banktypes.MsgSend{
			FromAddress: ica.String(), ToAddress: recovery.String(), Amount: coins(10)}}, icatypes.EncodingProtobuf)
		require.NoError(t, err)
		data := icatypes.InterchainAccountPacketData{Type: icatypes.EXECUTE_TX, Data: payload}
		packet := channeltypes.NewPacket(data.GetBytes(), 1, port, "channel-0", icatypes.HostPortID, channel,
			zeroHeight, farTimeout(ctx))
		before := tApp.App.BankKeeper.GetAllBalances(c, ica)
		ack := module.OnRecvPacket(c, packet, attacker)
		if i == 0 {
			require.True(t, ack.Success(), string(ack.Acknowledgement()))
			require.NotEqual(t, before, tApp.App.BankKeeper.GetAllBalances(c, ica))
			continue
		}
		require.False(t, ack.Success(), "listed interchain account")
		require.Equal(t, before, tApp.App.BankKeeper.GetAllBalances(c, ica), "nothing executed")

		// Native host callbacks under the lock.
		counterparty := channeltypes.NewCounterparty(port, "channel-0")
		_, err = module.OnChanOpenInit(c, channeltypes.ORDERED, []string{connection}, icatypes.HostPortID, channel,
			nil, counterparty, version)
		require.Error(t, err)
		require.Error(t, module.OnChanOpenAck(c, icatypes.HostPortID, channel, "channel-0", version))
		require.NoError(t, module.OnChanOpenConfirm(c, icatypes.HostPortID, channel))
		require.Error(t, module.OnChanCloseInit(c, icatypes.HostPortID, channel))
		require.NoError(t, module.OnChanCloseConfirm(c, icatypes.HostPortID, channel))
		require.Error(t, module.OnAcknowledgementPacket(c, packet, []byte("{}"), attacker))
		require.Error(t, module.OnTimeoutPacket(c, packet, attacker))
	}
}

func farTimeout(ctx sdk.Context) uint64 { return uint64(ctx.BlockTime().Add(time.Hour).UnixNano()) }
