#include "TraceAssembler.h"
#include "TracePayloadBuffer.h"
#include "Classify.h"
#include "EnginePrep.h"
#include "crypto/vm/boc.h"
#include "crypto/vm/cells/CellBuilder.h"
#include "td/utils/base64.h"
#include "td/utils/crypto.h"

namespace {

schema::Transaction transaction(unsigned id, unsigned seqno) {
  schema::Transaction tx{};
  tx.hash = td::sha256_bits256("tx" + std::to_string(id));
  tx.account = block::StdAddress(0, tx.hash);
  tx.mc_seqno = seqno;
  tx.lt = 10 * id;
  tx.now = seqno;
  tx.orig_status = tx.end_status = schema::AccountStatus::active;
  schema::TrComputePhase_vm compute{};
  compute.success = true;
  tx.description.emplace<schema::TransactionDescr_ord>().compute_ph = compute;
  return tx;
}

void connect(schema::Transaction& sender, schema::Transaction& recipient) {
  auto& msg = sender.out_msgs.emplace_back();
  msg.hash = td::sha256_bits256("msg" + recipient.hash.to_hex());
  msg.source = std::to_string(sender.account.workchain) + ":" + sender.account.addr.to_hex();
  msg.destination = std::to_string(recipient.account.workchain) + ":" + recipient.account.addr.to_hex();
  msg.created_lt = sender.lt + sender.out_msgs.size();
  msg.value = schema::CurrencyCollection{td::make_refint(1000000), {}};
  msg.body = vm::CellBuilder().finalize();
  msg.body_boc = vm::std_boc_serialize(msg.body).move_as_ok().as_slice().str();
  recipient.in_msg = msg;
}

ParsedBlockPtr assemble(TraceAssembler& assembler, unsigned seqno, std::vector<schema::Transaction> txs) {
  auto block = std::make_shared<ParsedBlock>();
  block->blocks_.emplace_back().transactions = std::move(txs);
  bool done = false;
  assembler.assemble(seqno, block, td::PromiseCreator::lambda([&](td::Result<ParsedBlockPtr> result) {
    CHECK(result.move_as_ok() == block);
    done = true;
  }));
  CHECK(done);
  return block;
}

void broken_inputs(const std::string& dir) {
  auto missing = transaction(1, 99);
  auto leaf = transaction(2, 100);
  auto root = transaction(3, 100);
  auto left = transaction(4, 101);
  auto right = transaction(5, 102);
  root.account = block::StdAddress(-1, td::Bits256::ones());
  connect(missing, leaf);
  connect(missing, root);
  connect(root, left);
  connect(root, right);

  TraceAssembler assembler(dir, false, TraceAssembler::EdgeMode::details);
  assembler.set_expected_seqno(100);
  auto block = assemble(assembler, 100, {leaf, root});
  CHECK(block->traces_.size() == 2);
  for (const auto& t : block->traces_) {
    CHECK(t.state == schema::Trace::broken && t.nodes_ == 1 && t.edges_ == 0);
    CHECK(t.pending_edges_ == (t.trace_id == root.hash ? 2 : 0));
    CHECK(t.edges.size() == static_cast<std::size_t>(t.pending_edges_) + 1);
    CHECK(t.edges.front().broken && t.edges.front().right_tx == t.trace_id);
  }
  const auto snapshot = assembler.capture_snapshot();
  CHECK(snapshot->traces.size() == 1 && snapshot->edges.size() == 2 && snapshot->healthy == 0);
  auto drain = [&](TraceAssembler& a) {
    auto first = assemble(a, 101, {left});
    const auto& t = first->traces_.at(0);
    CHECK(t.state == schema::Trace::broken && t.trace_id == root.hash);
    CHECK(t.nodes_ == 2 && t.edges_ == 1 && t.pending_edges_ == 1);
    auto last = assemble(a, 102, {right});
    const auto& end = last->traces_.at(0);
    CHECK(end.state == schema::Trace::broken && end.trace_id == root.hash);
    CHECK(end.nodes_ == 3 && end.edges_ == 2 && end.pending_edges_ == 0);
    const auto empty = a.capture_snapshot();
    CHECK(empty->traces.empty() && empty->edges.empty());
  };
  drain(assembler);

  // Pack only after the live trace has changed and disappeared.
  save_state(dir, 100, snapshot->pack()).ensure();
  auto state = read_state(dir, 100).move_as_ok();
  const auto& restored = state.pending_traces.at(root.hash);
  CHECK(!state.needs_resave && restored->root_account == root.account);
  CHECK(restored->nodes == 1 && restored->pending_edges == 2 && state.pending_edges.size() == 2);
  TraceAssembler restarted(dir, false);
  CHECK(restarted.restore_state(100).move_as_ok() == 100);
  restarted.set_expected_seqno(101);
  drain(restarted);

  // Recreate the legacy layout, including both kinds of stuck broken root.
  state.pending_traces.emplace(leaf.hash, std::make_shared<TraceImpl>(100, leaf));
  for (const auto* tx : {&leaf, &root}) {
    auto& t = *state.pending_traces.at(tx->hash);
    t.state = schema::Trace::broken;
    ++t.pending_edges;
    auto hash = tx->in_msg->hash;
    state.pending_edges.emplace(hash, TraceEdgeImpl{tx->hash, hash, 0, std::nullopt, tx->hash,
                                                  schema::TraceEdge::ord, true, true});
  }
  msgpack::sbuffer legacy;
  msgpack::pack(legacy, state.pending_traces);
  msgpack::pack(legacy, state.pending_edges);
  save_state(dir, 100, std::string(legacy.data(), legacy.size())).ensure();
  CHECK(read_state(dir, 100).move_as_ok().needs_resave);
  const auto summary = restarted.preload_state(100, 100, 1).move_as_ok();
  CHECK(summary.total == 1 && summary.healthy == 0 && summary.pending_ids.empty());
  restarted.install_preloaded();
  restarted.set_expected_seqno(101);
  drain(restarted);
}

void snapshot_progress() {
  TraceSnapshotProgress progress;
  CHECK(!progress.begin(0, 0));
  auto first = progress.begin(101, 90);
  CHECK(first && first->write && first->seqno == 100);
  CHECK(!progress.begin(102, 91));
  progress.finish(true, true);
  CHECK(!progress.begin(101, 90));
  auto advanced = progress.begin(102, 90);
  CHECK(advanced && advanced->write && advanced->seqno == 101);
  progress.finish(false, false);
  CHECK(progress.begin(102, 90).value().write);
  progress.finish(true, false);
  CHECK(!progress.begin(102, 90).value().write);
  progress.finish(true, true);
  CHECK(!progress.begin(102, 91).value().write);
  progress.finish(true, true);
  CHECK(!progress.begin(102, 91));
  progress.reset();
  CHECK(progress.begin(102, 91).value().write);
  progress.reset();
  CHECK(!progress.begin(102, 91));
  progress.finish(true, true);
  CHECK(progress.begin(102, 91).value().write);
  progress.finish(true, true);
  progress.reset(101);
  CHECK(!progress.begin(102, 91).value().write);
  progress.finish(true, true);
  CHECK(!progress.begin(102, 91));
}

void replay_branch() {
  const auto live = mch::live_bounds(101, 101, 100, std::nullopt, 50);
  CHECK(live.scan_from == 100 && live.no_insert_below == 101 && live.classify_from == 101);
  CHECK(mch::live_bounds(101, 101, 1, std::nullopt, 0).scan_from == 101);
  CHECK(mch::live_bounds(101, 101, 0, std::nullopt, UINT32_MAX).scan_from == 1);
  CHECK(mch::live_bounds(101, 101, 1, mch::SnapshotInfo{98, 70}, 5).scan_from == 70);
  const auto stale = mch::live_bounds(101, 105, 97, mch::SnapshotInfo{94, 90}, 2);
  CHECK(stale.scan_from == 99 && stale.no_insert_below == 101 && stale.classify_from == 105);

  auto root = transaction(1, 100);
  root.in_msg.emplace().hash = td::sha256_bits256("external");
  root.in_msg->destination = "0:" + root.account.addr.to_hex();
  auto left = transaction(2, 100);
  auto right = transaction(3, 101);
  connect(root, left);
  connect(root, right);

  mch::ReplayRun task;
  task.mode = mch::RunMode::task;
  task.selected_only = true;
  task.classify_from = task.classify_to = 101;
  mch::TracePayloadBuffer none(task);
  task.expected.push_back({root.hash, 100, 101, 3});
  mch::TracePayloadBuffer selected(task), all(live);
  TraceAssembler compact("", false), detailed("", false, TraceAssembler::EdgeMode::details);
  compact.set_expected_seqno(live.scan_from);
  detailed.set_expected_seqno(live.scan_from);
  std::vector<schema::Transaction> txs{left, root};  // exercise LT ordering
  for (unsigned i = 4; i < 1003; ++i) txs.push_back(transaction(i, 100));
  auto warm = assemble(compact, 100, txs);
  auto full = assemble(detailed, 100, std::move(txs));
  const auto cut = compact.capture_snapshot();
  CHECK(cut->healthy == 1 && cut->oldest_healthy == 100 && cut->edges.size() == 1);
  for (const auto& t : warm->traces_) CHECK(t.edges.capacity() == 0);
  for (const auto& t : full->traces_) {
    if (t.trace_id != root.hash) continue;
    CHECK(t.edges_ == 2 && t.pending_edges_ == 1 && t.edges.size() == 3);
    CHECK(t.edges[0].type == schema::TraceEdge::ext);
    CHECK(t.edges[1].left_tx == root.hash && t.edges[1].right_tx == left.hash);
    CHECK(t.edges[2].incomplete && t.edges[2].msg_hash == right.in_msg->hash);
  }
  warm->account_interfaces_.try_emplace(root.account);
  full->account_interfaces_.try_emplace(root.account);
  CHECK(none.add_block(100, *warm).empty() && none.counters().peak_entries == 0);
  CHECK(selected.add_block(100, *warm).empty());
  CHECK(selected.counters().filtered == 999 && selected.counters().buffered_txs == 2);
  CHECK(all.add_block(100, *full).size() == 999 && all.counters().peak_entries == 1000);
  auto end = assemble(compact, 101, {right});
  auto detailed_end = assemble(detailed, 101, {right});
  auto inputs = selected.add_block(101, *end);
  auto reference = all.add_block(101, *detailed_end);
  CHECK(selected.counters().peak_entries == 1 && selected.counters().entries == 0);
  CHECK(inputs.size() == 1 && reference.size() == 1);
  for (const auto* input : {&inputs.front(), &reference.front()}) {
    const auto& t = input->trace;
    CHECK(!input->skipped && t.state == schema::Trace::complete && t.trace_id == root.hash);
    CHECK(t.mc_seqno_start == 100 && t.mc_seqno_end == 101 && t.nodes_ == 3 && t.edges_ == 3 && !t.pending_edges_);
    CHECK(input->txs.size() == 3 && input->interfaces.contains(root.account));
    for (const auto& tx : input->txs) {
      CHECK(tx.trace_id == root.hash && tx.in_msg->trace_id == root.hash);
      for (const auto& msg : tx.out_msgs) CHECK(msg.trace_id == root.hash);
    }
  }
  CHECK(inputs.front().trace.edges.empty() && reference.front().trace.edges.size() == 1);
  auto prep = mch::make_engine_prep().move_as_ok();
  auto classify = [&](const auto& input) {
    return mch::classify(*prep, td::base64_encode(root.hash.as_slice()), input.txs, input.interfaces,
                         nullptr, nullptr).classified;
  };
  const auto a = classify(inputs.front());
  const auto b = classify(reference.front());
  CHECK(a.outcome == b.outcome && !a.rows.empty() && a.rows.size() == b.rows.size());
  for (std::size_t i = 0; i < a.rows.size(); ++i) {
    CHECK(a.rows[i].action_id == b.rows[i].action_id && a.rows[i].type == b.rows[i].type);
    CHECK(a.rows[i].tx_hashes == b.rows[i].tx_hashes && a.rows[i].encoded_payload == b.rows[i].encoded_payload);
  }
}

}  // namespace

void test_trace_assembly(const std::string& dir) {
  broken_inputs(dir);
  snapshot_progress();
  replay_branch();
}
