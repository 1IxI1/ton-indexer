#include "DbScanner.h"
#include "td/utils/tests.h"
#include "validator/block-handle.hpp"
#include "vm/boc.h"
#include "vm/dict.h"

namespace {

using Cell = td::Ref<vm::Cell>;
using db_scanner::FetchMode;
using db_scanner::PendingQueries;
using db_scanner::ShardBlockWalk;

ton::BlockIdExt block_id(unsigned seqno, ton::ShardId shard = ton::shardIdAll) {
  td::Bits256 hash = vm::CellBuilder().store_long(seqno, 32).finalize()->get_hash().bits();
  return {0, shard, seqno, hash, hash};
}

ton::validator::ConstBlockHandle handle(const ton::BlockIdExt& id, unsigned mc, const ton::BlockIdExt& prev) {
  auto result = std::make_shared<ton::validator::BlockHandleImpl>(id);
  result->set_merge(false);
  result->set_prev(prev);
  result->set_masterchain_ref_block(mc);
  result->flushed_upto(result->version());
  return result;
}

// Drive the scanner's request rounds without a live RootDb.
struct ShardDb {
  std::map<ton::BlockIdExt, ton::validator::ConstBlockHandle> handles;
  unsigned handle_reads{0}, data_reads{0}, state_reads{0};

  void run(ShardBlockWalk& walk) {
    for (auto batch = walk.take_pending(); !batch.empty(); batch = walk.take_pending()) {
      for (const auto& request : batch) {
        ++handle_reads;
        walk.add_handle(handles.at(request.id), request.top);
      }
    }
    for (const auto& read : walk.reads()) {
      ++state_reads;
      if (read.need_data) ++data_reads;
    }
  }
};

void address(vm::CellBuilder& b, int suffix) {
  b.store_long(4, 3).store_long(0, 8).store_zeroes(248).store_long(suffix, 8);
}

Cell body(unsigned id) {
  return vm::CellBuilder().store_long(id, 32).store_ref(vm::CellBuilder().store_long(7, 3).finalize()).finalize();
}

Cell state_init(unsigned id) {
  return vm::CellBuilder().store_long(4, 5).store_ref(vm::CellBuilder().store_long(id, 8).finalize()).finalize();
}

void payload(vm::CellBuilder& b, const Cell& content, bool by_ref, const Cell& init, bool init_by_ref) {
  b.store_long(init.not_null(), 1);
  if (init.not_null()) {
    b.store_long(init_by_ref, 1);
    if (init_by_ref) b.store_ref(init);
    else b.append_cellslice(vm::load_cell_slice(init));
  }
  b.store_long(by_ref, 1);
  if (by_ref) b.store_ref(content);
  else b.append_cellslice(vm::load_cell_slice(content));
}

Cell internal(unsigned lt, const Cell& content, const Cell& init = {}) {
  vm::CellBuilder b;
  b.store_long(4, 4);  // internal, ihr_disabled
  address(b, 1);
  address(b, 2);
  b.store_long(1, 4).store_long(42, 8).store_long(0, 1)  // value, no extra currencies
      .store_long(1, 4).store_long(3, 8)                 // extra_flags or legacy ihr_fee
      .store_long(0, 4).store_long(lt, 64).store_long(1000, 32);
  payload(b, content, lt % 2, init, lt % 3 == 0);
  return b.finalize();
}

Cell external(bool by_ref, int init_kind, unsigned fee, bool source) {
  vm::CellBuilder b;
  b.store_long(2, 2);
  if (source) b.store_long(1, 2).store_long(8, 9).store_long(42, 8);
  else b.store_long(0, 2);
  address(b, 2);
  b.store_long(fee != 0, 4);
  if (fee) b.store_long(fee, 8);
  payload(b, body(77), by_ref, init_kind ? state_init(12) : Cell{}, init_kind == 2);
  return b.finalize();
}

Cell transaction(int account, const Cell& in, const std::vector<Cell>& out) {
  vm::Dictionary messages(15);
  for (std::size_t i = 0; i < out.size(); ++i) {
    CHECK(messages.set_ref(td::BitArray<15>{static_cast<int>(i)}, out[i]));
  }
  vm::CellBuilder refs;
  CHECK(refs.store_maybe_ref(in));
  CHECK(messages.append_dict_to_bool(refs));
  auto hashes = vm::CellBuilder().store_long(0x72, 8).store_zeroes(512).finalize();
  // Ordinary transaction with skipped compute, no action/bounce phases.
  auto description = vm::CellBuilder().store_zeroes(11).store_long(1, 1).store_zeroes(2).finalize();
  return vm::CellBuilder().store_long(7, 4).store_zeroes(248).store_long(account, 8)
      .store_long(100 + account, 64).store_zeroes(256 + 64).store_long(1000, 32)
      .store_long(out.size(), 15).store_zeroes(4).store_ref(refs.finalize())
      .store_zeroes(5).store_ref(hashes).store_ref(description).finalize();
}

std::string boc(const Cell& cell) {
  return vm::std_boc_serialize(cell, vm::BagOfCells::Mode::WithCRC32C).move_as_ok().as_slice().str();
}

// Compare all message fields used by ClickHouse, including the nullable init hash.
void compare_rows(const schema::Message& full, const schema::Message& cells) {
  auto amount = [](const std::optional<td::RefInt256>& value) -> std::optional<std::int64_t> {
    if (!value) return std::nullopt;
    return value.value()->to_long();
  };
  CHECK(full.hash == cells.hash && full.hash_norm == cells.hash_norm);
  CHECK(full.source == cells.source && full.destination == cells.destination);
  CHECK(full.value.has_value() == cells.value.has_value());
  if (full.value) CHECK(full.value->grams->to_long() == cells.value->grams->to_long());
  CHECK(amount(full.fwd_fee) == amount(cells.fwd_fee) && amount(full.ihr_fee) == amount(cells.ihr_fee));
  CHECK(amount(full.import_fee) == amount(cells.import_fee) && amount(full.extra_flags) == amount(cells.extra_flags));
  CHECK(full.created_lt == cells.created_lt && full.created_at == cells.created_at && full.opcode == cells.opcode);
  CHECK(full.ihr_disabled == cells.ihr_disabled && full.bounce == cells.bounce && full.bounced == cells.bounced);
  CHECK(full.body->get_hash() == cells.body->get_hash() && full.body_boc == boc(full.body));
  CHECK(full.init_state.not_null() == cells.init_state.not_null());
  CHECK(full.init_state_boc.has_value() == full.init_state.not_null());
  if (full.init_state.not_null()) {
    CHECK(full.init_state->get_hash() == cells.init_state->get_hash());
    CHECK(*full.init_state_boc == boc(full.init_state));
  }
  CHECK(cells.body_boc.empty() && !cells.init_state_boc);
}

}  // namespace

TEST(TonDbScanner, unchanged_shard_top) {
  const auto top = handle(block_id(42), 100, block_id(41));
  const auto prev = handle(block_id(41), 99, block_id(40));
  for (auto mode : {FetchMode::Index, FetchMode::Full}) {
    for (unsigned mc : {100U, 101U}) {
      ShardDb db;
      db.handles = {{top->id(), top}, {prev->id(), prev}};
      ShardBlockWalk walk(mc, mode);
      walk.add_top(top->id());
      db.run(walk);
      ASSERT_EQ(walk.reads().size(), 1u);
      const auto& read = walk.reads().front();
      ASSERT_TRUE(read.top && read.handle->id() == top->id());
      ASSERT_TRUE(read.in_diff == (mc == 100));
      ASSERT_EQ(db.handle_reads, mc == 100 ? 2u : 1u);
      ASSERT_EQ(db.data_reads, mc == 100 || mode == FetchMode::Full ? 1u : 0u);
      ASSERT_EQ(db.state_reads, 1u);
    }
  }
}

TEST(TonDbScanner, split_branches_share_one_predecessor_read) {
  const auto left = block_id(43, ton::shardIdAll >> 1);
  const auto right = block_id(43, ton::shardIdAll | (ton::shardIdAll >> 1));
  ShardDb db;
  db.handles = {{left, handle(left, 100, block_id(42))}, {right, handle(right, 100, block_id(42))},
                {block_id(42), handle(block_id(42), 100, block_id(41))},
                {block_id(41), handle(block_id(41), 99, block_id(40))}};
  ShardBlockWalk walk(100, FetchMode::Index);
  walk.add_top(left);
  walk.add_top(right);
  db.run(walk);
  ASSERT_EQ(db.handle_reads, 4u);
  ASSERT_EQ(db.data_reads, 3u);
  ASSERT_EQ(db.state_reads, 3u);
  ASSERT_TRUE(!walk.reads().back().top && walk.reads().back().in_diff);
}

TEST(TonDbScanner, pending_queries_share_only_inflight_reads) {
  using Snapshot = schema::MasterchainBlockDataState;
  PendingQueries queries;
  const PendingQueries::Key key{100, FetchMode::Full};
  ShardDb db;
  db.handles.emplace(block_id(42), handle(block_id(42), 99, block_id(41)));
  unsigned starts = 0, replies = 0, errors = 0;
  auto request = [&](PendingQueries::Key id) {
    auto done = td::PromiseCreator::lambda([&](td::Result<Snapshot> result) {
      if (result.is_error()) {
        CHECK(result.error().code() == 404);
        ++errors;
      } else {
        auto snapshot = result.move_as_ok();
        CHECK(snapshot.shard_blocks_.size() == 1 && snapshot.shard_blocks_[0].block_state.not_null());
        snapshot.shard_blocks_.clear();
        ++replies;
      }
    });
    if (queries.add(id, std::move(done))) {
      ++starts;
      ShardBlockWalk walk(id.first, id.second);
      walk.add_top(block_id(42));
      db.run(walk);
    }
  };
  // Hold the DB completion until all ten callers are waiting.
  for (int i = 0; i < 10; ++i) request(key);
  ASSERT_EQ(starts, 1u);
  ASSERT_EQ(db.handle_reads, 1u);
  ASSERT_EQ(db.state_reads, 1u);
  ASSERT_EQ(db.data_reads, 1u);
  ASSERT_EQ(replies, 0u);
  request({100, FetchMode::Index});
  request({101, FetchMode::Full});
  ASSERT_EQ(starts, 3u);
  Snapshot data;
  data.shard_blocks_.push_back({{}, body(1), {}});
  queries.finish(key, Snapshot(data));
  ASSERT_EQ(replies, 10u);
  queries.finish({100, FetchMode::Index}, Snapshot(data));
  queries.finish({101, FetchMode::Full}, Snapshot(data));
  ASSERT_EQ(replies, 12u);
  for (int i = 0; i < 10; ++i) request(key);
  ASSERT_EQ(starts, 4u);
  queries.finish(key, td::Status::Error(404, "missing block"));
  ASSERT_EQ(errors, 10u);
  request(key);
  ASSERT_EQ(starts, 5u);
  queries.finish(key, std::move(data));
  ASSERT_EQ(replies, 13u);
}

TEST(TonDbScanner, message_rows_and_serialization_per_masterchain_block) {
  // Reproduce the multiplicities of the complete webhook cases with TL-B
  // transactions: 11 sender/receiver pairs across 8 MC blocks.
  struct Sample { unsigned pairs, receiver_outputs; };
  const Sample samples[] = {{1, 2}, {1, 2}, {3, 2}, {1, 1}, {1, 1}, {1, 1}, {1, 0}, {2, 2}};
  std::size_t rows = 0, contents = 0, unpacked = 0, serialized = 0;
  for (auto [pairs, outputs] : samples) {
    ParseQuery::MessageCache full, cells(MessageBocs::CellsOnly);
    auto parse = [&](const Cell& root) {
      auto tx = ParseQuery::parse_transaction(root, 0, 12, &full).move_as_ok();
      auto ch = ParseQuery::parse_transaction(root, 0, 12, &cells).move_as_ok();
      CHECK(tx.in_msg && ch.in_msg && tx.out_msgs.size() == ch.out_msgs.size());
      auto check = [&](const schema::Message& a, const schema::Message& b) {
        compare_rows(a, b);
        ++rows;
        contents += 1 + a.init_state.not_null();
      };
      check(*tx.in_msg, *ch.in_msg);
      for (std::size_t i = 0; i < tx.out_msgs.size(); ++i) check(tx.out_msgs[i], ch.out_msgs[i]);
      return tx;
    };
    for (unsigned i = 0; i < pairs; ++i) {
      const unsigned id = 4 * i + 1;
      // One MC shares a StateInit between transfers; another shares a body
      // between three different outgoing messages.
      auto init = state_init(pairs == 2 ? 1 : id);
      auto input = internal(id, body(id), outputs ? Cell{} : init);
      auto transfer = internal(id + 1, body(id + 1), outputs ? init : Cell{});
      std::vector<Cell> sent, received;
      if (!outputs) sent.push_back(internal(id + 2, body(id + 2)));
      sent.push_back(transfer);
      if (outputs) received.push_back(internal(id + 2, body(pairs == 3 ? 99 : id + 2)));
      if (outputs == 2) received.push_back(internal(id + 3, body(id + 3)));
      auto sender = transaction(1, input, sent);
      auto receiver = transaction(2, transfer, received);
      // Account traversal can visit either end first.
      auto first = parse(i % 2 ? receiver : sender);
      auto second = parse(i % 2 ? sender : receiver);
      auto& outgoing = (i % 2 ? second : first).out_msgs;
      auto& incoming = *(i % 2 ? first : second).in_msg;
      CHECK(outgoing.size() == sent.size());
      for (std::size_t j = 0; j < sent.size(); ++j) CHECK(outgoing[j].hash == sent[j]->get_hash().bits());
      CHECK(incoming.hash == outgoing.back().hash && incoming.body.get() == outgoing.back().body.get());
      outgoing.back().trace_id = td::Bits256::ones();
      incoming.trace_id = td::Bits256::zero();
      CHECK(outgoing.back().trace_id != incoming.trace_id);
    }
    unpacked += full.unpacked_messages();
    serialized += full.serialized_cells();
    ASSERT_EQ(cells.unpacked_messages(), full.unpacked_messages());
    ASSERT_EQ(cells.serialized_cells(), 0u);
  }
  ASSERT_EQ(rows, 51u);
  ASSERT_EQ(unpacked, 40u);
  ASSERT_EQ(contents, 72u);
  ASSERT_EQ(serialized, 48u);
}

TEST(TonDbScanner, delayed_delivery_and_version_change) {
  auto init = state_init(42);
  auto transfer = internal(2, init, init);
  ParseQuery::MessageCache sending, receiving;
  auto sender = ParseQuery::parse_transaction(transaction(1, {}, {transfer}), 0, 11, &sending).move_as_ok();
  auto receiver = ParseQuery::parse_transaction(transaction(2, transfer, {}), 0, 12, &receiving).move_as_ok();
  const auto& out = sender.out_msgs.front();
  const auto& in = *receiver.in_msg;
  ASSERT_TRUE(out.hash == in.hash && out.body.get() != in.body.get());
  ASSERT_TRUE(!out.extra_flags && out.ihr_fee.value()->to_long() == 3);
  ASSERT_TRUE(in.extra_flags.value()->to_long() == 3 && in.ihr_fee.value()->to_long() == 0);
  ASSERT_TRUE(out.body_boc == *out.init_state_boc && out.body_boc == in.body_boc);
  ASSERT_EQ(sending.serialized_cells(), 1u);
  ASSERT_EQ(receiving.serialized_cells(), 1u);
  auto legacy = ParseQuery::parse_message(transfer, 11, &receiving).move_as_ok();
  ASSERT_TRUE(!legacy.extra_flags && legacy.ihr_fee.value()->to_long() == 3);
  ASSERT_EQ(receiving.unpacked_messages(), 2u);
  ASSERT_EQ(receiving.serialized_cells(), 1u);
}

TEST(TonDbScanner, external_hash_matches_canonical_message) {
  td::Bits256 expected = external(true, 0, 0, false)->get_hash().bits();
  ParseQuery::MessageCache cells(MessageBocs::CellsOnly);
  for (bool ref : {false, true}) {
    for (int init : {0, 1, 2}) {
      for (unsigned fee : {0U, 7U}) {
        for (bool source : {false, true}) {
          auto root = external(ref, init, fee, source);
          auto full = ParseQuery::parse_message(root, 12).move_as_ok();
          auto ch = ParseQuery::parse_message(root, 12, &cells).move_as_ok();
          compare_rows(full, ch);
          ASSERT_TRUE(full.hash_norm == expected);
          ASSERT_TRUE(ext_in_msg_get_normalized_hash(root).move_as_ok() == expected);
          ASSERT_TRUE((full.hash == expected) == (ref && !init && !fee && !source));
        }
      }
    }
  }
  ASSERT_EQ(cells.serialized_cells(), 0u);
  ASSERT_TRUE(ext_in_msg_get_normalized_hash(internal(1, body(1))).is_error());
}
