#include "BlockEmulator.h"
#include "TraceTestUtils.h"

#include <type_traits>

struct McBlockEmulatorTest {
  static void check() {
    auto external = trace_test::message(901, true);
    auto outgoing = trace_test::message(902);
    auto root = trace_test::node(external, {outgoing}, FinalityState::Finalized);
    auto child = trace_test::node(outgoing, {}, FinalityState::Finalized, 110);
    TransactionInfo tx;
    tx.root = root->transaction_root;
    tx.account = root->address;
    tx.in_msg_hash = external->get_hash().bits();
    tx.hash = tx.root->get_hash().bits();
    tx.block_id = root->block_id;
    tx.mc_block_seqno = 100;
    tx.out_msgs.push_back(OutMsgInfo{outgoing->get_hash().bits(), outgoing});
    McBlockEmulator parser({}, [](ton::BlockSeqno) {}, {}, {});
    std::vector<EmuRequest> requests;
    auto partial = parser.construct_commited_trace(tx, requests, {}, 1);
    ASSERT_EQ(1u, requests.size());
    ASSERT_EQ(1u, partial->children.size());
    ASSERT_TRUE(partial->finality_state == FinalityState::Finalized);
    TransactionInfo receiving{};
    receiving.root = child->transaction_root;
    receiving.account = child->address;
    receiving.in_msg_hash = outgoing->get_hash().bits();
    receiving.hash = receiving.root->get_hash().bits();
    receiving.block_id = child->block_id;
    receiving.mc_block_seqno = 100;
    parser.index_.receivers.emplace(receiving.in_msg_hash, 0);
    parser.txs_.push_back(std::move(receiving));
    requests.clear();
    auto complete = parser.construct_commited_trace(tx, requests, {}, 1);
    ASSERT_TRUE(requests.empty());
    ASSERT_EQ(1u, complete->children.size());
    ASSERT_TRUE(complete->children[0] != nullptr);
    ASSERT_EQ(2, complete->transactions_count());
    ASSERT_EQ(0, complete->emulated_transactions_count());
  }

  static TransactionInfo tx(unsigned lt, const td::Ref<vm::Cell>& in, std::vector<td::Ref<vm::Cell>> out,
                            bool root = false) {
    TransactionInfo result{};
    result.lt = lt;
    result.in_msg_hash = in->get_hash().bits();
    result.hash = result.in_msg_hash;
    if (root) {
      result.trace_ids = TraceIds{result.hash, result.in_msg_hash, trace_test::hash('a')};
    }
    for (auto& msg : out) {
      result.out_msgs.push_back({msg->get_hash().bits(), msg});
    }
    return result;
  }

  static void check_links() {
    using namespace trace_test;
    InterblockTraceStore store;
    auto root = message(1, true), local = message(2), later = message(3), last = message(4);
    vm::CellBuilder external;
    external.store_long(3, 2);  // ext_out
    address(external);
    auto out = external.store_long(0, 2).store_long(100, 64).store_long(1000, 32).store_long(0, 2).finalize();
    std::vector<TransactionInfo> first{tx(20, local, {later}), tx(10, root, {local, out}, true)};
    ASSERT_TRUE(store.resolve(first).complete);
    ASSERT_EQ(1u, store.finalized_.size());
    ASSERT_TRUE(store.finalized_.count(later->get_hash().bits()));
    ASSERT_TRUE(store.confirmed_.empty());

    ton::BlockId signed_id{0, ton::shardIdAll, 2};
    auto orphan = message(5);
    for (auto output : {last, orphan}) {
      std::vector<TransactionInfo> version{tx(30, later, {output})};
      ASSERT_TRUE(store.resolve(version, signed_id).complete);
    }
    ASSERT_EQ(1u, store.finalized_.size());
    ASSERT_EQ(2u, store.confirmed_.size());
    std::vector<TransactionInfo> child{tx(40, last, {})};
    ASSERT_TRUE(store.resolve(child, ton::BlockId{0, ton::shardIdAll, 3}).complete);
    ASSERT_EQ(2u, store.confirmed_.size());
    store.close_confirmed(signed_id);
    ASSERT_TRUE(store.confirmed_.empty());
    ASSERT_TRUE(store.confirmed_outputs_.empty());
    std::vector<TransactionInfo> second{tx(30, later, {last})};
    ASSERT_TRUE(store.resolve(second).complete);
    ASSERT_EQ(1u, store.finalized_.size());
    ASSERT_TRUE(store.finalized_.count(last->get_hash().bits()));
    std::vector<TransactionInfo> third{tx(40, last, {})};
    ASSERT_TRUE(store.resolve(third).complete);
    ASSERT_EQ(first.front().hash, third.front().trace_ids->root_tx_hash);
    ASSERT_TRUE(store.finalized_.empty());
  }

  static void check_conflicting_versions() {
    using namespace trace_test;
    InterblockTraceStore store;
    const ton::BlockId sender{0, ton::shardIdAll, 10}, receiver{0, ton::shardIdAll, 11};
    auto transfer = message(501);
    for (unsigned i : {1u, 2u}) {
      std::vector<TransactionInfo> version{tx(10, message(i, true), {transfer}, true)};
      ASSERT_TRUE(store.resolve(version, sender).complete);
    }
    std::vector<TransactionInfo> target{tx(20, transfer, {})};
    ASSERT_TRUE(!store.resolve(target, receiver).complete);
    ASSERT_TRUE(!target.front().trace_ids);
    ASSERT_TRUE(!store.resolve(target).complete);
    store.close_confirmed(sender);
    ASSERT_TRUE(store.confirmed_.empty());
    ASSERT_TRUE(store.confirmed_outputs_.empty());
  }

  static void check_positions() {
    using namespace trace_test;
    static_assert(std::is_same_v<BlockTraceIndex::Positions::mapped_type, std::size_t>);
    auto root = message(100, true), next = message(101), end = message(102);
    std::vector<td::Ref<vm::Cell>> payouts{next};
    for (unsigned i = 1; i < 100; ++i) {
      payouts.push_back(message(200 + i));
    }
    McBlockEmulator parser({}, [](ton::BlockSeqno) {}, {}, {});
    parser.blocks_left_to_parse_ = 3;
    std::vector<TransactionInfo> receivers{tx(30, end, {}), tx(20, next, {end})};
    parser.block_parsed({}, std::move(receivers));
    std::vector<TransactionInfo> senders{tx(10, root, payouts, true)};
    const auto* original_outputs = senders.front().out_msgs.data();
    parser.block_parsed({}, std::move(senders));
    auto index = parser.trace_store_->resolve(parser.txs_);
    ASSERT_TRUE(index.complete);
    ASSERT_EQ(0u, index.interblock_lookups);
    ASSERT_EQ(101u, index.senders.size());
    ASSERT_TRUE(parser.txs_.front().out_msgs.data() == original_outputs);
    for (const auto& msg : payouts) {
      ASSERT_EQ(0u, index.senders.at(msg->get_hash().bits()));
    }
    ASSERT_EQ(parser.txs_.front().hash, parser.txs_.back().trace_ids->root_tx_hash);
    ASSERT_EQ(99u, parser.trace_store_->finalized_.size());
  }
};

TEST(FinalizedBlock, ordinary_emulator_keeps_tail_requests_and_committed_children) {
  McBlockEmulatorTest::check();
}

TEST(FinalizedBlock, only_undelivered_internal_messages_survive_finalization) {
  McBlockEmulatorTest::check_links();
}

TEST(FinalizedBlock, conflicting_signed_versions_cannot_supply_a_canonical_root) {
  McBlockEmulatorTest::check_conflicting_versions();
}

TEST(FinalizedBlock, payout_indexes_share_sorted_transactions_and_resolve_local_chains) {
  McBlockEmulatorTest::check_positions();
}
