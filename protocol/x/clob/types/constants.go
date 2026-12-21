package types

import (
	"time"
)

// ShortBlockWindow represents the maximum number of blocks past the current block height that a
// `MsgPlaceOrder` or `MsgCancelOrder` message will be considered valid by the validator.
const ShortBlockWindow uint32 = 40

// MaxMsgBatchCancelBatchSize represents the maximum number of cancels that a MsgBatchCancel
// can have in one Msg.
const MaxMsgBatchCancelBatchSize uint32 = 100

// MaxShortTermClobTxBytes bounds the size of a short-term CLOB tx accepted into the local mempool.
// Short-term CLOB txs are fee- and gas-free and their raw bytes are re-emitted verbatim in the
// operations tx, so padding inflates the proposed block. A legitimate single-signer short-term tx is
// well under 4 KiB, so 8 KiB is a generous node-local CheckTx bound, far below max_tx_bytes.
const MaxShortTermClobTxBytes = 8 * 1024

// MaxShortTermClobFeeCoins bounds the number of fee coins allowed on fee-free short-term CLOB txs
// during initial CheckTx, blocking multi-denom fee padding (note: MaxShortTermClobTxBytes remains
// the primary overall size bound).
const MaxShortTermClobFeeCoins = 1

// MaxMatchGroupBytes bounds the estimated encoded size of a single regular taker match group
// (short-term maker placements + taker placement + match fills) in MemClob, ensuring no single
// match group can exceed the block operations budget and stall subsequent risk operations.
const MaxMatchGroupBytes = 256 * 1024

// MaxLiquidationMatchGroupBytes bounds the encoded size of a single liquidation match group so
// an attacker cannot place a padded dust wall in front of a liquidation to make it unfittable.
// Partial liquidations continue cleanly on subsequent blocks without escalating to deleveraging.
const MaxLiquidationMatchGroupBytes = 64 * 1024

// MaxLiquidationMakerTxBytes is the largest Short-Term maker placement a liquidation will pull into
// the operations queue. Larger makers stay resting, so padding a few txs to MaxShortTermClobTxBytes
// cannot use up MaxLiquidationMatchGroupBytes in a handful of dust fills. Unpadded placements are a
// few hundred bytes.
const MaxLiquidationMakerTxBytes = 1024

// MaxReplayOperationsBytes is the operations queue size past which PrepareCheckState stops replaying
// Short-Term orders that would match. The last order replayed can add one more match group, and
// stateful orders are always replayed.
const MaxReplayOperationsBytes = 1 * 1024 * 1024

// MaxOperationsBytesAfterLiquidations is the operations queue size past which liquidations stop
// adding more than one fill each. Replay and liquidations are queued ahead of deleveraging, so this
// leaves the rest of the block's operations lane (about 3 MiB of a 4 MiB block) for the deleveraging
// operations that follow them.
const MaxOperationsBytesAfterLiquidations = 2 * 1024 * 1024

// MaxCheckTxOperationsBytes is the operations queue size past which CheckTx counts, and rejects
// unless the cap is in shadow mode, non-reduce-only Short-Term orders that would match. Operations
// queued in CheckTx sit behind the block's liquidations and deleveraging, so this bounds the local
// backlog and does not protect them.
const MaxCheckTxOperationsBytes = 2 * 1024 * 1024

// StatefulOrderTimeWindow represents the maximum amount of time in seconds past the current block time that a
// long-term/conditional `MsgPlaceOrder` message will be considered valid by the validator.
const StatefulOrderTimeWindow time.Duration = 95 * 24 * time.Hour // 95 days.

// ConditionalOrderTriggerMultiplier represents the multiplier used to calculate the upper and lower bounds of
// the trigger price for a conditional order.
// The upper bound is calculated as:
//
//	upper_bound = (1 + min_price_change_ppm / 1_000_000 * conditional_order_trigger_multiplier) * oracle_price
//
// The lower bound is calculated as:
//
//	lower_bound = (1 - min_price_change_ppm / 1_000_000 * conditional_order_trigger_multiplier) * oracle_price
const ConditionalOrderTriggerMultiplier uint64 = 5
