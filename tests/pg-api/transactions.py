"""Transaction filters, page sizes and message partitions on a disposable v1.4 database."""
from history import ACCOUNT, BOC, BODY, EMPTY, POOL, api, block, check_comment, database, key, state_fixture

A, B, C = ACCOUNT, POOL, "0:" + "3" * 64


def fixture(db):
    state_fixture(db)
    db.execute("INSERT INTO _ton_indexer_progress(id,finalized_mc_seqno) VALUES (1,101)")
    db.execute("INSERT INTO message_contents VALUES (%s,%s)", (BODY, BOC))
    for height in (100, 101):
        db.execute(f"CREATE TABLE messages_{height} PARTITION OF messages FOR VALUES FROM ({height}) TO ({height + 1})")
        block(db, height, False)

    # Block 101 has 200 transactions at LT 101..300, starting with A,A,B,C in descending order.
    owners = {298: B, 297: C}
    with db.cursor() as cur:
        cur.executemany("""INSERT INTO transactions(account,hash,lt,block_workchain,block_shard,block_seqno,
            mc_block_seqno,trace_id,prev_trans_hash,prev_trans_lt,now,orig_status,end_status,total_fees,
            account_state_hash_before,account_state_hash_after,descr)
            VALUES (%s,%s,%s,-1,-9223372036854775808,101,101,%s,%s,%s,101,'active','active',1,%s,%s,'ord')""",
            [(owners.get(n, A), key(n), n, key(n), key(n - 1), n - 1, key(1), key(2)) for n in range(102, 301)])
    db.execute("""INSERT INTO messages(tx_hash,tx_lt,mc_seqno,msg_hash,direction,trace_id,body_hash)
                  SELECT hash,lt,mc_block_seqno,hash,'in',trace_id,%s FROM transactions WHERE lt>101""", (EMPTY,))
    db.execute("UPDATE messages SET opcode=20481 WHERE mc_seqno=101 AND direction='in'")
    db.execute("UPDATE messages SET opcode=-1 WHERE mc_seqno=100")
    # The same hash and LT in an unrelated partition must neither match EXISTS nor add an outbound message.
    db.execute("""INSERT INTO messages(tx_hash,tx_lt,mc_seqno,msg_hash,direction,trace_id,body_hash,opcode)
                  VALUES (%s,101,99,%s,'out',%s,%s,-1)""", (key(101), key(999), key(101), EMPTY))


def check_filters(get):
    page = get("transactions", exclude_account=A, limit=2)
    assert [tx["account"] for tx in page["transactions"]] == [B, C]
    assert set(page["address_book"]) == {B, C}
    assert get("transactions", exclude_account=A, offset=1, limit=1)["transactions"] == page["transactions"][1:]
    assert get("transactions", account=[A, B], exclude_account=A)["transactions"] == page["transactions"][:1]
    assert not get("transactions", account=A, exclude_account=A)["transactions"]
    assert not get("transactions", hash=key(300), exclude_account=A)["transactions"]
    filtered = get("transactions", exclude_account=[A, C], direction="in", opcode=20481)
    assert filtered["transactions"] == page["transactions"][:1]
    for path, field in (("transactionsByMessage", "transactions"), ("messages", "messages")):
        rows = get(path, opcode="20481", limit=2)[field]
        assert len(rows) == 2 and rows == get(path, opcode="0x00005001", limit=2)[field]
        assert not get(path, opcode="0x20481")[field]
    older, = get("transactionsByMessage", opcode=-1)["transactions"]
    assert older["hash"] == key(100)
    assert get("transactionsByMessage", opcode="0xffffffff")["transactions"] == [older]


def check_pages(get, size):
    expected = [key(n) for n in range(300, 100, -1)]
    paths = get("doc.json")["paths"]
    for path, filters in (("transactions", dict(start_lt=101)),
                          ("transactionsByMasterchainBlock", dict(seqno=101)),
                          ("transactionsByMessage", dict(opcode=20481))):
        params = paths[f"/api/v3/{path}"]["get"]["parameters"]
        limit = next(p for p in params if p["name"] == "limit")
        if "default" in limit:
            assert limit["default"] == size
        else:
            assert "-default-limit" in limit["description"] and "100" in limit["description"]
        for offset in (0, size):
            rows = get(path, offset=offset, **filters)["transactions"]
            assert [tx["hash"] for tx in rows] == expected[offset:offset + size]
        rows = get(path, offset=1, limit=2, **filters)["transactions"]
        assert [tx["hash"] for tx in rows] == expected[1:3]


def check_message_partitions(db, get):
    page = get("transactions", sort="asc", limit=2)["transactions"]
    assert [tx["hash"] for tx in page] == [key(100), key(101)]
    for tx in page:
        single, = get("transactionsByMasterchainBlock", seqno=tx["mc_block_seqno"], sort="asc", limit=1)["transactions"]
        assert single == tx
    outgoing, = page[1]["out_msgs"]
    check_comment(outgoing)

    # Compare a hash-only lookup with the single-block and multi-block predicates.
    for heights in ([], [101], [100, 101]):
        query = "EXPLAIN (COSTS OFF) SELECT M.msg_hash FROM messages M WHERE M.tx_hash = ANY(%s::text[]::tonhash[])"
        args = [[key(100), key(101)]]
        if heights:
            query += " AND M.mc_seqno = ANY(%s::int[])"
            args.append(heights)
        plan = db.execute(query, args).fetchall()
        text = "\n".join(line for line, in plan)
        assert ("messages_default" in text) == (not heights), text
        for height in (100, 101):
            assert (f"messages_{height}" in text) == (not heights or height in heights), text


def main():
    with database("standalone") as (db, dsn):
        fixture(db)
        with api(dsn) as get:
            check_filters(get)
            check_pages(get, 100)
            check_message_partitions(db, get)
        with api(dsn, extra_args=["-default-limit", "10"]) as get:
            check_pages(get, 10)
    print("transaction filters and pages OK")


if __name__ == "__main__":
    main()
