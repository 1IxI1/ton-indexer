#include "InsertBlocks.h"
#include "InsertClientPool.h"
#include "clickhouse/columns/nullable.h"
#include "clickhouse/columns/numeric.h"
#include "clickhouse/columns/string.h"
#include "td/utils/base64.h"
#include "vm/cells/CellBuilder.h"

#include <algorithm>
#include <stdexcept>

namespace {

using namespace clickhouse;

td::Bits256 bits(char value) {
    auto hash = td::Bits256::zero();
    hash.as_slice().fill(value);
    return hash;
}

std::string encoded(char value) {
    return td::base64_encode(bits(value).as_slice());
}

ColumnRef column(const Block& block, const char* name) {
    for (std::size_t i = 0; i < block.GetColumnCount(); ++i) {
        if (block.GetColumnName(i) == name) return block[i];
    }
    throw std::runtime_error(std::string("Missing ClickHouse column: ") + name);
}

InsertTaskStruct task(std::uint32_t seqno) {
    InsertTaskStruct result{seqno, std::make_shared<ParsedBlock>(), {}};
    schema::Block block{};
    block.mc_block_seqno = seqno;
    block.transaction_fees = td::make_refint(0);
    block.import_fees = td::make_refint(0);
    block.created = td::make_refint(0);
    block.burned = td::make_refint(0);
    block.root_hash = block.file_hash = block.rand_seed = block.created_by = encoded('R');
    result.parsed_block_->blocks_.push_back(std::move(block));
    return result;
}

schema::Transaction transaction(char account, std::uint64_t lt, char before, char after) {
    schema::Transaction tx{};
    tx.account = block::StdAddress(0, bits(account));
    tx.lt = lt;
    tx.hash = bits(account);
    tx.trace_id = td::Bits256::zero();
    tx.prev_trans_hash = td::Bits256::zero();
    tx.account_state_hash_before = bits(before);
    tx.account_state_hash_after = bits(after);
    tx.total_fees.grams = td::make_refint(0);
    tx.description = schema::TransactionDescr_ord{};
    return tx;
}

void check_states() {
    std::vector<InsertTaskStruct> tasks;
    tasks.push_back(task(1));
    auto& parsed = *tasks.front().parsed_block_;
    auto& txs = parsed.blocks_.front().transactions;
    txs.push_back(transaction('x', 10, 'A', 'B'));
    txs.push_back(transaction('x', 20, 'B', 'C'));
    auto& active = parsed.account_states_.emplace_back();
    active.account = txs.back().account;
    active.hash = txs.back().account_state_hash_after;
    active.last_trans_lt = txs.back().lt;
    active.timestamp = 100;
    active.account_status = "active";
    active.balance.grams = td::make_refint(42);
    auto add_deleted = [&](char account, std::uint64_t lt, std::uint32_t timestamp) {
        auto& tx = txs.emplace_back(transaction(account, lt, 'C', 'N'));
        tx.end_status = schema::AccountStatus::nonexist;
        schema::AccountState state{};
        state.account = tx.account;
        state.hash = tx.account_state_hash_after;
        state.last_trans_lt = lt;
        state.timestamp = timestamp;
        state.account_status = "nonexist";
        state.balance.grams = td::make_refint(0);
        parsed.account_states_.push_back(state);
    };
    add_deleted('y', 30, 101);
    add_deleted('z', 40, 102);
    // Same LT on a different account; same account and hash at another LT.
    txs.push_back(transaction('w', 30, 'C', 'N'));
    txs.push_back(transaction('y', 25, 'C', 'N'));
    add_deleted('v', 50, 103);
    parsed.account_states_.back().hash = bits('!');  // account and LT match, post-state does not

    for (int pass = 0; pass < 2; ++pass) {
        auto block = clickhouse_storage::transactions(tasks, txs.size());
        CHECK(block.GetRowCount() == txs.size() && block.GetColumnCount() == 73);
        auto before = column(block, "account_state_hash_before")->As<ColumnFixedString>();
        auto after = column(block, "account_state_hash_after")->As<ColumnFixedString>();
        CHECK(before->At(0) == encoded('A') && after->At(0) == encoded('B'));
        CHECK(before->At(1) == after->At(0) && after->At(1) == encoded('C'));
        auto timestamps = column(block, "account_state_timestamp")->As<ColumnNullableT<ColumnUInt32>>();
        auto lts = column(block, "account_state_last_trans_lt")->As<ColumnNullableT<ColumnUInt64>>();
        CHECK(timestamps->At(1) == 100 && lts->At(1) == 20);
        CHECK(column(block, "account_state_balance")->As<ColumnNullableT<ColumnUInt64>>()->At(1) == 42);
        CHECK(timestamps->At(2) == 101 && lts->At(2) == 30);
        CHECK(timestamps->At(3) == 102 && lts->At(3) == 40);
        for (auto i : {0, 4, 5, 6}) {
            CHECK(!timestamps->At(i) && !lts->At(i));
        }
        std::reverse(parsed.account_states_.begin(), parsed.account_states_.end());
    }
}

void check_flags_and_master() {
    std::vector<InsertTaskStruct> tasks;
    for (unsigned flags = 0; flags < 4; ++flags) {
        auto& parsed = *tasks.emplace_back(task(flags + 1)).parsed_block_;
        parsed.blocks_.front().after_split = flags & 1;
        parsed.blocks_.front().want_split = flags & 2;
        schema::JettonMasterDataV2 master{};
        master.address = block::StdAddress(0, bits('x'));
        master.total_supply = td::make_refint(1);
        master.code_hash = bits('M');
        master.data_hash = bits('D');
        master.jetton_wallet_code_hash = bits(flags == 2 ? 'W' : 'O');
        master.last_transaction_lt = flags == 2 ? 10 : flags;
        parsed.account_interfaces_[master.address].push_back(master);
    }
    const auto block = clickhouse_storage::blocks(tasks);
    CHECK(block.GetRowCount() == 4);
    for (unsigned i = 0; i < 4; ++i) {
        CHECK(column(block, "after_split")->As<ColumnUInt8>()->At(i) == (i & 1));
        CHECK(column(block, "want_split")->As<ColumnUInt8>()->At(i) == (i >> 1));
    }
    const auto masters = clickhouse_storage::jetton_masters(tasks);
    CHECK(masters.GetRowCount() == 1 && masters.GetColumnCount() == 10);
    CHECK(column(masters, "code_hash")->As<ColumnFixedString>()->At(0) == encoded('M'));
    CHECK(column(masters, "jetton_wallet_code_hash")->As<ColumnFixedString>()->At(0) == encoded('W'));
    CHECK(column(masters, "last_transaction_lt")->As<ColumnUInt64>()->At(0) == 10);
}

void check_batch_size() {
    std::vector<InsertTaskStruct> tasks;
    auto first = task(1);
    auto& txs = first.parsed_block_->blocks_.front().transactions;
    txs.push_back(transaction('x', 10, 'A', 'B'));
    txs.push_back(transaction('x', 11, 'B', 'C'));
    schema::Message msg{};
    msg.hash = bits('i');
    msg.body = vm::CellBuilder().finalize();
    txs[0].in_msg = msg;
    msg.hash = bits('o');
    txs[0].out_msgs = {msg, msg};
    CHECK(first.get_queue_state().msgs_ == 3);
    tasks.push_back(std::move(first));
    auto& second = *tasks.emplace_back(task(2)).parsed_block_;
    second.blocks_.front().transactions.push_back(transaction('y', 20, 'D', 'E'));
    second.blocks_.front().transactions.back().out_msgs.push_back(msg);
    // A second traversal after the move would count this extra message.
    txs[1].in_msg = msg;
    CHECK(tasks.front().get_queue_state().msgs_ == 3);
    const auto size = clickhouse_storage::batch_size(tasks);
    txs[1].in_msg.reset();
    CHECK(size.mc_blocks_ == 2 && size.blocks_ == 2 && size.txs_ == 3 && size.msgs_ == 4);
    const auto transactions = clickhouse_storage::transactions(tasks, size.txs_);
    const auto messages = clickhouse_storage::messages(tasks, size.msgs_);
    CHECK(transactions.GetRowCount() == 3 && messages.GetRowCount() == 4 && messages.GetColumnCount() == 26);
    auto lts = column(messages, "tx_lt")->As<ColumnUInt64>();
    CHECK(lts->At(0) == 10 && lts->At(1) == 10 && lts->At(2) == 10 && lts->At(3) == 20);
    auto hashes = column(messages, "hash")->As<ColumnFixedString>();
    CHECK(hashes->At(0) == encoded('i') && hashes->At(1) == encoded('o'));

    struct Buffer {
        std::vector<int> data;
        void Reserve(std::size_t n) { data.reserve(n); }
    } a, b;
    clickhouse_storage::reserve_columns(size.msgs_, &a, &b);
    for (auto* buffer : {&a, &b}) {
        const auto capacity = buffer->data.capacity();
        for (int i = 0; i < size.msgs_; ++i) buffer->data.push_back(i);
        CHECK(buffer->data.capacity() == capacity);
    }
}

struct FakeClient {
    static inline int created = 0;
    explicit FakeClient(const ClientOptions&) { ++created; }
};

void check_client_pool() {
    clickhouse_storage::InsertClientPool<FakeClient> pool(ClientOptions{}, 2);
    for (int i = 0; i < 100; ++i) pool.with_client([](FakeClient&) {});
    CHECK(FakeClient::created == 1);
    pool.with_client([&](FakeClient& outer) {
        pool.with_client([&](FakeClient& inner) {
            CHECK(&outer != &inner);
            bool full = false;
            try { pool.with_client([](FakeClient&) {}); } catch (const std::logic_error&) { full = true; }
            CHECK(full);
        });
    });
    CHECK(FakeClient::created == 2);
    bool failed = false;
    try {
        pool.with_client([](FakeClient&) { throw std::runtime_error("insert failed"); });
    } catch (const std::runtime_error&) {
        failed = true;
    }
    CHECK(failed);
    pool.with_client([](FakeClient&) {});
    CHECK(FakeClient::created == 3);
}

}  // namespace

void check_insert_batches() {
    check_states();
    check_flags_and_master();
    check_batch_size();
    check_client_pool();
}
