package types

import (
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// MatchGuard lets the app refuse matches of selected orders and the replay of
// selected short-term order placements. All methods must be deterministic for
// a given context, because OrderLocked decides both memclob matching on the
// check state and the validation of proposed matches in DeliverTx.
type MatchGuard interface {
	// OrderLocked reports whether order may not take part in a match; taker
	// is true for the taker side.
	OrderLocked(ctx sdk.Context, order MatchableOrder, taker bool) bool
	// CheckTxPolicy returns an error when the app's transaction policy
	// refuses tx. It is applied to the transaction of every short-term order
	// placement replayed from the operations queue, before the order is placed
	// again.
	CheckTxPolicy(ctx sdk.Context, tx sdk.Tx) error
	// IsRefusal reports whether err is a refusal of the guard's policy.
	IsRefusal(err error) bool
}
