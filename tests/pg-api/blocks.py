"""Finalized masterchain bounds, exact block lookups and unchanged shard tips."""
from contextlib import ExitStack

from history import api, block, database

MASTER = dict(workchain=-1, shard="8000000000000000")


def check_shard_state(db, get, master):
    # Indexing starts at 100. The shard tip was last updated in round 99.
    db.execute("INSERT INTO shard_state VALUES (100,0,-9223372036854775808,7)")
    error = get("masterchainBlockShardState", seqno=100, status=503)
    assert "incomplete shard state" in error["error"] and "blocks" not in error
    assert get("masterchainBlockShards", seqno=100)["blocks"] == [master]

    db.execute("""INSERT INTO blocks SELECT (jsonb_populate_record(b,
        jsonb_build_object('workchain',0,'seqno',7,'mc_block_seqno',99))).*
        FROM blocks b WHERE workchain=-1 AND seqno=100""")
    tip, = get("blocks", workchain=0, shard=MASTER["shard"], seqno=7)["blocks"]
    assert tip["masterchain_block_ref"]["seqno"] == 99
    assert get("masterchainBlockShardState", seqno=100)["blocks"] == [master, tip]
    assert get("masterchainBlockShards", seqno=100)["blocks"] == [master]


def main():
    with ExitStack() as stack:
        _, state = stack.enter_context(database("state"))
        cold, archive = stack.enter_context(database("cold"))
        for n in (99, 100):
            cold.execute(f"CREATE TABLE blocks_{n} PARTITION OF blocks FOR VALUES FROM ({n}) TO ({n + 1})")
        cold.execute("INSERT INTO _ton_indexer_progress(id,finalized_mc_seqno) VALUES (1,100)")
        with api(archive, state) as get:
            get("masterchainInfo", status=404)
            block(cold, 100, False)
            first, = get("blocks", **MASTER, seqno=100)["blocks"]
            assert get("masterchainInfo") == dict(first=first, last=first)
            check_shard_state(cold, get, first)
            assert not get("blocks", **MASTER, seqno=99)["blocks"]
            get("masterchainBlockShardState", seqno=99, status=404)
            get("transactionsByMasterchainBlock", seqno=99, status=404)

            cold.execute("UPDATE _ton_indexer_progress SET finalized_mc_seqno=101")
            get("masterchainInfo", status=404)  # The exact finalized block is absent.
            block(cold, 101, False)
            last, = get("blocks", **MASTER, seqno=101)["blocks"]
            assert not get("blocks", **MASTER, seqno=101, mc_seqno=100)["blocks"]
            assert get("masterchainInfo") == dict(first=first, last=last)

        hot, recent = stack.enter_context(database("hot"))
        block(hot, 101, True)
        hot.execute("INSERT INTO _ton_indexer_progress(id,finalized_mc_seqno) VALUES (1,101)")
        hot.execute("INSERT INTO _ton_hot_cold_split VALUES (1,101,101,%s)", (2**31 + 101,))
        cold.execute("UPDATE _ton_indexer_progress SET finalized_mc_seqno=100")
        with api(archive, state, recent) as get:
            # Exact masterchain lookups stay on the assigned side even for short pages.
            assert get("blocks", **MASTER, seqno=100)["blocks"] == [first]
            assert get("blocks", **MASTER, seqno=101)["blocks"] == [last]
            assert get("masterchainInfo") == dict(first=first, last=last)
            cold.execute("UPDATE _ton_indexer_progress SET finalized_mc_seqno=101")
            hot.execute("UPDATE _ton_indexer_progress SET finalized_mc_seqno=100")
            assert not get("blocks", **MASTER, seqno=101)["blocks"]
            get("masterchainBlockShardState", seqno=101, status=404)


if __name__ == "__main__":
    main()
