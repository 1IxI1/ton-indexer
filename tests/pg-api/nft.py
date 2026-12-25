"""NFT pages and current listings with separate history and state databases."""

from history import ACCOUNT, api, database, key
from state import BIG, CODE, COLLECTION, ITEM, SALE, addr, history_data, state_data


def check_transfers(history, get):
    history.execute("""INSERT INTO nft_transfers(tx_hash,tx_lt,tx_now,mc_seqno,tx_aborted,query_id,
        nft_item_address,nft_item_index,new_owner) VALUES (%s,101,101,101,false,1,%s,0,%s)""",
                    (key(101), addr(51), ACCOUNT))
    page = get("nft/transfers", limit=2)
    single, member = page["nft_transfers"]
    assert single["nft_collection"] == "" and single["old_owner"] == ""
    assert member["nft_collection"] == COLLECTION
    assert set(page["address_book"]) == {addr(51), ACCOUNT, ITEM, COLLECTION, SALE}
    assert page["metadata"][COLLECTION]["is_indexed"]


def check_pages(db, get):
    db.execute("""UPDATE nft_collections SET collection_content='{"name":"shared"}' WHERE address=%s""",
               (COLLECTION,))
    db.execute("UPDATE nft_items SET index=2 WHERE address=%s", (ITEM,))
    db.execute("""INSERT INTO nft_items(source_mc_seqno,address,init,index,collection_address,
        owner_address,real_owner,last_transaction_lt,code_hash,data_hash)
        SELECT 104, ('0:' || lpad(to_hex(10000+i),64,'0'))::tonaddr, true, i, %s, %s, %s, i, %s, %s
        FROM generate_series(1,1015) i WHERE i<>2""", (COLLECTION, addr(52), addr(52), CODE, CODE))
    db.execute("DELETE FROM nft_items WHERE index IN (3, 1002)")
    for address, collection in [(addr(51), None), (addr(53), addr(54))]:
        db.execute("""INSERT INTO nft_items(source_mc_seqno,address,init,index,collection_address,
            last_transaction_lt,code_hash,data_hash) VALUES (104,%s,true,0,%s,104,%s,%s)""",
                   (address, collection, CODE, CODE))

    def items(**params):
        return get("nft/items", x_no_address_book=True, x_no_metadata=True, **params)["nft_items"]

    for owner, include in [(SALE, False), (ACCOUNT, True)]:
        item, = items(collection_address=COLLECTION, owner_address=owner,
                      include_on_sale=include, index=["1", "2"], limit=1)
        assert item["address"] == ITEM
    collection, = get("nft/collections", collection_address=COLLECTION)["nft_collections"]
    for offset, limit in [(1, 100), (1000, 10)]:
        page = items(collection_address=COLLECTION, offset=offset, limit=limit)
        expected = db.execute("""SELECT address::text FROM nft_items WHERE collection_address=%s
            ORDER BY index,id LIMIT %s OFFSET %s""", (COLLECTION, limit, offset))
        assert [r["address"] for r in page] == [r[0] for r in expected]
        assert len(page) == limit and all(r["collection"] == collection for r in page)
    mixed = items(address=[ITEM, addr(51), addr(53), addr(10001)], sort_by_last_transaction_lt=True)
    assert [r["address"] for r in mixed] == [ITEM, addr(51), addr(53), addr(10001)]
    assert [r["collection"] for r in mixed] == [collection, None, None, collection]


def check_getgems(db, get):
    buyer, auction = addr(55), addr(56)

    def item():
        return get("nft/items", address=ITEM)["nft_items"][0]

    active = item()
    assert active["on_sale"] and active["sale_contract_address"] == SALE and active["real_owner"] == ACCOUNT
    assert get("nft/sales", address=SALE)["nft_sales"][0]["nft_item"] == active

    db.execute("UPDATE getgems_nft_sales SET is_complete=true WHERE address=%s", (SALE,))
    db.execute("UPDATE nft_items SET owner_address=%s, real_owner=%s WHERE address=%s", (buyer, buyer, ITEM))
    sold = item()
    assert not sold["on_sale"] and "sale_contract_address" not in sold and "real_owner" not in sold
    assert get("nft/sales", address=SALE)["nft_sales"][0]["nft_item"] == sold

    db.execute("""INSERT INTO getgems_nft_auctions(source_mc_seqno,address,nft_addr,nft_owner,
        end_flag,end_time,is_canceled) VALUES (104,%s,%s,%s,false,4102444800,false)""", (auction, ITEM, buyer))
    db.execute("UPDATE nft_items SET owner_address=%s WHERE address=%s", (auction, ITEM))
    listed = item()
    assert listed["on_sale"] and listed["auction_contract_address"] == auction and listed["real_owner"] == buyer
    # The current auction need not be in the requested list of contracts.
    page = get("nft/sales", address=SALE)
    old, = page["nft_sales"]
    assert old["details"]["is_complete"] and old["nft_owner_address"] == ACCOUNT
    assert old["nft_item"] == listed and {auction, buyer} <= page["address_book"].keys()
    assert get("nft/sales", address=auction)["nft_sales"][0]["nft_item"] == listed


def check_telemint(db, get):
    token = addr(57)
    db.execute("""INSERT INTO telemint_nft_items(source_mc_seqno,address,token_name,end_time,
        last_transaction_lt,code_hash,data_hash) VALUES (104,%s,'example',4102444800,103,%s,%s)""",
               (token, key(1), key(2)))
    db.execute("""INSERT INTO nft_items(source_mc_seqno,address,init,index,collection_address,
        owner_address,real_owner,content,last_transaction_lt,code_hash,data_hash)
        VALUES (104,%s,true,%s,%s,%s,%s,'{"name":"token"}',104,%s,%s)""",
               (token, BIG, COLLECTION, ACCOUNT, ACCOUNT, CODE, CODE))
    item, = get("nft/items", address=token)["nft_items"]
    sale, = get("nft/sales", address=token)["nft_sales"]
    assert sale["nft_address"] == token and sale["details"]["token_name"] == "example"
    assert sale["nft_item"] == item and item["on_sale"] and item["index"] == str(BIG)
    assert item["owner_address"] == ACCOUNT and item["content"] == {"name": "token"}
    assert item["collection"]["address"] == COLLECTION

    db.execute("DELETE FROM nft_items WHERE address=%s", (token,))
    fallback = get("nft/sales", address=token)["nft_sales"][0]["nft_item"]
    assert fallback["address"] == token and fallback["init"] and fallback["index"] == "example"
    assert fallback["last_transaction_lt"] == "103" and fallback["code_hash"] == key(1)
    assert fallback["on_sale"] and fallback["collection"] is None
    db.execute("UPDATE telemint_nft_items SET end_time=1 WHERE address=%s", (token,))
    assert not get("nft/sales", address=token)["nft_sales"]


if __name__ == "__main__":
    with database("cold") as (history, pg), database("state") as (state, state_pg):
        history_data(history)
        state_data(state)
        with api(pg, state_pg) as get:
            check_transfers(history, get)
            check_pages(state, get)
            check_getgems(state, get)
            check_telemint(state, get)
    print("NFT pages and current listings OK")
