-- Account balances are summed from ledger entries when read, instead of
-- being cached on ledger_accounts and updated by every posting.
--
-- The cached balance forced each posting to lock its account rows until the
-- payment's transaction committed. Every capture in a currency touches the
-- same platform_revenue account, so captures queued on that one row: a load
-- test at ~75 captures/s pushed the queue past the 5 s finalize timeout.
-- Entries are already the source of truth (reconciliation compared the two),
-- so the cache is removed rather than repaired.

-- Covering index: a balance is an index-only scan over one account's entries.
CREATE INDEX ledger_entries_balance_idx ON ledger_entries (account_id) INCLUDE (direction, amount);

ALTER TABLE ledger_accounts DROP COLUMN balance;
