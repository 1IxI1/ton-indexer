# ClickHouse history: upgrading existing datasets

New `nft_transfers` tables use `ReplacingMergeTree(transaction_lt)` with
`ORDER BY (mc_seqno, transaction_lt, nft_item_index, transaction_hash)`.
The sparse primary key remains the first three columns. Replacement uses the
full sorting key: transfers with the same LT and item index in different
collections survive `FINAL`, while replays of the same transfer collapse.

`CREATE TABLE IF NOT EXISTS` leaves the old sorting key in place. Check it with:

```sql
SELECT primary_key, sorting_key
FROM system.tables
WHERE database = currentDatabase() AND name = 'nft_transfers';
```

If `transaction_hash` is missing from `sorting_key`, index the entire required
range from the TON node into a **fresh ClickHouse database** (`--ch`), using a
separate `--working-dir`. Use separate destinations for optional Gramstat and
DEX data if enabled. Verify the key and coverage before switching readers.
Copying old rows cannot restore transfers already lost during merges, and
`--force` on the old table would merge them again.

Reindexing also repairs `blocks.want_split`, the before-state hash and nullable
post-state fields in `transactions`, and `jetton_masters.jetton_wallet_code_hash`.
For databases already using the new sorting key, replay affected ranges with
`--force --from <first-mc-seqno> --to <last-mc-seqno>`. Include the most recent
observation of each affected master. Use `FINAL` when checking replacements
before background merges have finished. Post-state fields remain NULL if the
parser has no matching account, transaction LT and post-state hash.
