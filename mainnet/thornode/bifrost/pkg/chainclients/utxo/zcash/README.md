# Transparent Zcash support

Shared Zcash address and transaction handling for Bifrost, THORChain and
simulation. Supports transparent and TEX addresses, v5 serialization (ZIP 225),
and ZIP 244 transaction IDs and signing digests. v6 (ZIP 229) is deferred.
Shielded payments are not supported.

Consensus selection uses Zebra's upgrade schedule, with expiry before the next
upgrade. Branch IDs come from the daemon without a compiled allowlist.
Bifrost checkpoints preserve the branch and expiry across retries.
Legacy v3/v4 decoding supports already-signed payloads; unfinished legacy
checkpoints cannot be converted to v5.

[Reference vectors](testdata/v5/README.md) cover serialization and signing digests.
Daemon and simulation tests exercise the configured Zebra version and network.
