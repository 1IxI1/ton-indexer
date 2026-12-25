#include "InsertManagerBase.h"
#include "td/utils/tests.h"

namespace {

// Hold the writer completions so the tests control capacity independently of the timer.
class RecordingManager : public InsertManagerBase {
 public:
  using Batches = std::vector<std::vector<std::uint32_t>>;
  Batches batches;
  std::vector<td::Promise<InsertResult>> writers;

  void create_insert_actor(std::vector<InsertTaskStruct> tasks, td::Promise<InsertResult> done) override {
    CHECK(!tasks.empty());
    auto& batch = batches.emplace_back();
    for (auto& task : tasks) {
      batch.push_back(task.mc_seqno_);
    }
    writers.push_back(std::move(done));
  }

  void get_existing_seqnos(td::Promise<std::vector<std::uint32_t>>, std::int32_t, std::int32_t) override { UNREACHABLE(); }
  void ensure_resume_state_initialized(td::Promise<bool>, std::int32_t) override { UNREACHABLE(); }
  void get_resume_seqno(td::Promise<ResumeState>, std::int32_t, std::int32_t) override { UNREACHABLE(); }

  void enqueue(std::uint32_t seqno, std::size_t txs, bool force = false) {
    auto block = std::make_shared<ParsedBlock>();
    block->blocks_.emplace_back().transactions.resize(txs);
    insert(seqno, std::move(block), force, {}, {});
  }

  void check_queue(QueueState expected) {
    get_insert_queue_state([expected](td::Result<QueueState> result) {
      const auto size = result.move_as_ok();
      CHECK(size == expected && size.traces_ == expected.traces_);
    });
  }

  void finish() {
    check_queue({});
    for (auto& done : writers) {
      if (done) done.set_value(InsertResult{});
    }
    td::actor::SchedulerContext::get().stop();
  }
};

class BackfillTest final : public RecordingManager {
 public:
  void start_up() override {
    set_insert_batch_size({100, 100, 10, 100});
    alarm();
    enqueue(1, 4);
    CHECK(batches.empty());
    enqueue(2, 6);
    CHECK((batches == Batches{{1, 2}}));
    enqueue(3, 3);
    check_queue({1, 1, 3, 0});
    alarm();
    CHECK((batches == Batches{{1, 2}, {3}}));

    enqueue(4, 8);
    enqueue(5, 5);
    CHECK((batches == Batches{{1, 2}, {3}, {4}}));
    check_queue({1, 1, 5, 0});
    enqueue(6, 11);
    CHECK((batches == Batches{{1, 2}, {3}, {4}, {5}, {6}}));
    check_queue({});

    set_insert_batch_size({100, 100, 100, 4});
    auto block = std::make_shared<ParsedBlock>();
    auto& txs = block->blocks_.emplace_back().transactions;
    txs.resize(2);
    txs[0].in_msg.emplace();
    txs[0].out_msgs.resize(1);
    txs[1].out_msgs.resize(1);
    block->traces_.resize(2);
    insert(7, block, false, {}, {});
    check_queue({1, 1, 2, 3, 2});
    // Change only the test fixture: rescanning on dequeue would leave nonzero counters.
    txs.clear();
    auto last = std::make_shared<ParsedBlock>();
    last->blocks_.emplace_back().transactions.emplace_back().in_msg.emplace();
    insert(8, std::move(last), false, {}, {});
    CHECK((batches.back() == std::vector<std::uint32_t>{7, 8}));
    check_queue({});

    // A configured trace cap is active independently of the other counters.
    set_insert_batch_size({100, 100, 100, 100, 2});
    insert(9, std::move(block), false, {}, {});
    CHECK((batches.back() == std::vector<std::uint32_t>{9}));
    finish();
  }
};

class LiveTest final : public RecordingManager {
 public:
  void start_up() override {
    // No alarm is armed: only completion of the previous writer can release the next batch.
    set_parallel_inserts_actors(1);
    set_insert_batch_size({100, 100, 10, 100});
    enqueue(1, 1, true);
    enqueue(2, 1, true);
    CHECK((batches == Batches{{1}}));
    writers.back().set_value(InsertResult{});
    td::actor::send_closure(actor_id(this), &LiveTest::after_first);
  }

  void after_first() {
    CHECK((batches == Batches{{1}, {2}}));
    enqueue(3, 4);
    enqueue(4, 6);
    enqueue(5, 3, true);
    writers.back().set_value(InsertResult{});
    td::actor::send_closure(actor_id(this), &LiveTest::after_second);
  }

  void after_second() {
    CHECK((batches == Batches{{1}, {2}, {3, 4}}));
    check_queue({1, 1, 3, 0});
    writers.back().set_value(InsertResult{});
    td::actor::send_closure(actor_id(this), &LiveTest::after_full_batch);
  }

  void after_full_batch() {
    CHECK((batches == Batches{{1}, {2}, {3, 4}, {5}}));
    finish();
  }
};

template <class TestManager>
void run_manager() {
  td::actor::Scheduler scheduler({td::actor::Scheduler::NodeInfo{1}});
  scheduler.run_in_context([] { td::actor::create_actor<TestManager>("insert").release(); });
  scheduler.run();
}

}  // namespace

TEST(InsertManager, backfill_limits_and_cached_counts) {
  run_manager<BackfillTest>();
}

TEST(InsertManager, live_flush_survives_busy_writer) {
  run_manager<LiveTest>();
}
