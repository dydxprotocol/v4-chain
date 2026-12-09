# Recovery lock activation proof

The first finalized block at or above the configured activation height and before expiry records the recovery lock commitment. This applies to a governance software upgrade with Cosmovisor and to a coordinated binary swap. The block's consensus timestamp determines whether the lock has expired. The marker persists after expiry and does not change.

The commitment is SHA-256 of the concatenation of two raw 32-byte digests, SHA-256 of the exact embedded `params.json` bytes followed by the validated `list_sha256` for `listed.txt`. The app stores the 32-byte commitment at the ASCII key `RecoveryLockActivation` in the `blocktime` store.

Set `RPC` to the CometBFT RPC URL and `HEIGHT` to the committed block height to inspect. Choose a retained height above 1 with a trusted header available at the following height.

```sh
curl -fsSG "$RPC/abci_query" \
  --data-urlencode 'path="/store/blocktime/key"' \
  --data-urlencode 'data=0x5265636f766572794c6f636b41637469766174696f6e' \
  --data-urlencode "height=\"$HEIGHT\"" \
  --data-urlencode 'prove=true'
```

Check that `result.response.code` is zero and `result.response.height` is the requested height. Base64-decode `result.response.value` and compare it to the expected commitment. Verify `result.response.proofOps` as a Cosmos SDK multistore membership proof for `/blocktime/RecoveryLockActivation` and that value, using the app hash in a trusted, verified header at `HEIGHT + 1`. The proof binds the marker to the network's committed state even when the block includes no recovery transactions.
