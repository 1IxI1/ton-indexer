#include "DbScanner.h"
#include "validator/interfaces/block.h"
#include "validator/interfaces/shard.h"
#include "td/actor/MultiPromise.h"
#include "Statistics.h"

using namespace ton::validator;

void db_scanner::ShardBlockWalk::enqueue(const ton::BlockIdExt& id, bool top) {
  if (id.id.seqno == 0) {
    LOG(WARNING) << "Skipping block workchain: " << id.id.workchain << " shard: " << id.id.shard << " seqno: 0";
    return;
  }
  if (seen_.insert(id).second) {
    pending_.push_back({id, top});
  }
}

void db_scanner::ShardBlockWalk::add_handle(ConstBlockHandle handle, bool top) {
  const bool in_diff = handle->masterchain_ref_block() == seqno_;
  if (!in_diff && !top) {
    return;
  }
  reads_.push_back({handle, top, in_diff, in_diff || mode_ == FetchMode::Full});
  // An unchanged top belongs in the snapshot, but its entire ancestry has
  // already been included by an earlier masterchain block.
  if (in_diff) {
    for (const auto& prev : handle->prev()) {
      enqueue(prev, false);
    }
  }
}

bool db_scanner::PendingQueries::add(Key key, td::Promise<schema::MasterchainBlockDataState> promise) {
  auto [it, first] = waiters_.try_emplace(key);
  it->second.push_back(std::move(promise));
  return first;
}

void db_scanner::PendingQueries::finish(Key key, td::Result<schema::MasterchainBlockDataState> result) {
  // Remove the entry before invoking callbacks: a retry must start a fresh read.
  auto requests = waiters_.extract(key);
  CHECK(!requests.empty());
  auto& waiters = requests.mapped();
  for (std::size_t i = 0; i + 1 < waiters.size(); ++i) {
    if (result.is_error()) {
      waiters[i].set_error(result.error().clone());
    } else {
      // Share immutable cells and handles, but let each caller set its own config.
      waiters[i].set_value(schema::MasterchainBlockDataState(result.ok()));
    }
  }
  waiters.back().set_result(std::move(result));
}

class GetBlockDataState: public td::actor::Actor {
private:
  td::actor::ActorId<ton::validator::RootDb> db_;
  td::Promise<schema::BlockDataState> promise_;
  ConstBlockHandle handle_;
  bool need_data_;

  td::Ref<BlockData> block_data_;
  td::Ref<vm::Cell> block_state_root_;
public:
  GetBlockDataState(td::actor::ActorId<ton::validator::RootDb> db, ConstBlockHandle handle,
                    td::Promise<schema::BlockDataState> promise, bool need_data = true) :
    db_(db),
    promise_(std::move(promise)),
    handle_(std::move(handle)),
    need_data_(need_data) {
  }

  void start_up() override {
    if (need_data_) {
      auto P = td::PromiseCreator::lambda([SelfId = actor_id(this)](td::Result<td::Ref<BlockData>> res) {
        td::actor::send_closure(SelfId, &GetBlockDataState::got_block_data, std::move(res));
      });
      td::actor::send_closure(db_, &RootDb::get_block_data, handle_, std::move(P));
    }

    auto R = td::PromiseCreator::lambda([SelfId = actor_id(this)](td::Result<td::Ref<vm::Cell>> res) {
      td::actor::send_closure(SelfId, &GetBlockDataState::got_block_state, std::move(res));
    });
    td::actor::send_closure(db_, &RootDb::get_block_state_root, handle_, std::move(R));
  }

  void got_block_data(td::Result<td::Ref<BlockData>> block_data) {
    if (block_data.is_error()) {
      promise_.set_error(block_data.move_as_error());
      stop();
      return;
    }

    block_data_ = block_data.move_as_ok();
    check_return();
  }

  void got_block_state(td::Result<td::Ref<vm::Cell>> block_state) {
    if (block_state.is_error()) {
      promise_.set_error(block_state.move_as_error());
      stop();
      return;
    }

    block_state_root_ = block_state.move_as_ok();
    check_return();
  }

  void check_return() {
    if ((!need_data_ || block_data_.not_null()) && block_state_root_.not_null()) {
      promise_.set_value({std::move(block_data_), std::move(block_state_root_), std::move(handle_)});
      stop();
    }
  }
};


//
// IndexQuery
//
class IndexQuery: public td::actor::Actor {
private:
  const ton::BlockSeqno mc_seqno_;
  td::actor::ActorId<ton::validator::RootDb> db_;
  td::Promise<schema::MasterchainBlockDataState> promise_;
  td::Timer timer_{true};

  td::Ref<BlockData> mc_block_data_;
  td::Ref<vm::Cell> mc_block_state_;
  ConstBlockHandle mc_block_handle_;

  int pending_{0};
  db_scanner::ShardBlockWalk walk_;
  schema::MasterchainBlockDataState result_;

public:
  IndexQuery(ton::BlockSeqno mc_seqno, db_scanner::FetchMode mode, td::actor::ActorId<ton::validator::RootDb> db,
             td::Promise<schema::MasterchainBlockDataState> promise) :
    mc_seqno_(mc_seqno),
    db_(db),
    promise_(std::move(promise)),
    walk_(mc_seqno, mode) {
  }

  void start_up() override {
    timer_.resume();
    auto P = td::PromiseCreator::lambda([SelfId = actor_id(this)](td::Result<ConstBlockHandle> R) {
      td::actor::send_closure(SelfId, &IndexQuery::got_mc_block_handle, std::move(R));
    });
    td::actor::send_closure(db_, &RootDb::get_block_by_seqno, ton::AccountIdPrefixFull(ton::masterchainId, ton::shardIdAll), mc_seqno_, std::move(P));
  }

  void got_mc_block_handle(td::Result<ConstBlockHandle> handle) {
    if (handle.is_error()) {
      promise_.set_error(handle.move_as_error());
      stop();
      return;
    }
    mc_block_handle_ = handle.move_as_ok();

    auto P = td::PromiseCreator::lambda([SelfId = actor_id(this)](td::Result<td::Ref<BlockData>> res) {
      td::actor::send_closure(SelfId, &IndexQuery::got_mc_block_data, std::move(res));
    });
    td::actor::send_closure(db_, &RootDb::get_block_data, mc_block_handle_, std::move(P));

    auto R = td::PromiseCreator::lambda([SelfId = actor_id(this)](td::Result<td::Ref<vm::Cell>> res) {
      td::actor::send_closure(SelfId, &IndexQuery::got_mc_block_state, std::move(res));
    });
    td::actor::send_closure(db_, &RootDb::get_block_state_root, mc_block_handle_, std::move(R));
  }

  void got_mc_block_data(td::Result<td::Ref<BlockData>> block_data) {
    if (block_data.is_error()) {
      promise_.set_error(block_data.move_as_error());
      stop();
      return;
    }

    mc_block_data_ = block_data.move_as_ok();
    pending_++;
    check_pending();
  }

  void got_mc_block_state(td::Result<td::Ref<vm::Cell>> state) {
    if (state.is_error()) {
      promise_.set_error(state.move_as_error());
      stop();
      return;
    }

    mc_block_state_ = state.move_as_ok();
    pending_++;
    check_pending();
  }

  void check_pending() {
    if (pending_ != 2) {
      return;
    }

    result_.shard_blocks_.push_back({mc_block_data_, mc_block_state_, mc_block_handle_});
    result_.shard_blocks_diff_.push_back({mc_block_data_, mc_block_state_, mc_block_handle_});

    fetch_shard_blocks();
  }

  void fetch_shard_blocks() {
    block::gen::ShardStateUnsplit::Record state;
    block::gen::McStateExtra::Record extra;
    block::ShardConfig shards_config;
    if (!(tlb::unpack_cell(mc_block_state_, state) &&
          tlb::unpack_cell(state.custom->prefetch_ref(), extra) && 
          shards_config.unpack(extra.shard_hashes))) {
      return error(td::Status::Error("cannot extract shard configuration from masterchain state extra information"));
    }

    for (const auto& s : shards_config.get_shard_hash_ids_ext(true)) {
      walk_.add_top(s);
    }
    fetch_block_handles();
  }

  void fetch_block_handles() {
    auto pending = walk_.take_pending();
    if (pending.empty()) {
      fetch_block_data_states();
      return;
    }

    auto P = td::PromiseCreator::lambda([SelfId = actor_id(this)](td::Result<td::Unit> R) {
      if (R.is_error()) {
        td::actor::send_closure(SelfId, &IndexQuery::error, R.move_as_error());
      } else {
        td::actor::send_closure(SelfId, &IndexQuery::fetch_block_handles);
      }
    });

    td::MultiPromise mp;
    auto ig = mp.init_guard();
    ig.add_promise(std::move(P));

    for (const auto& request : pending) {
      auto P = td::PromiseCreator::lambda([SelfId = actor_id(this), request, promise = ig.get_promise()](td::Result<BlockHandle> R) mutable {
        if (R.is_error()) {
          promise.set_error(R.move_as_error_prefix(PSTRING() << request.id.to_str() << ": "));
        } else {
          auto handle = R.move_as_ok();
          if (!handle->inited_masterchain_ref_block()) {
            promise.set_result(td::Status::Error(PSLICE () << "block " << handle->id().to_str() << " does not have masterchain ref block initialized"));
            return;
          }
          td::actor::send_closure(SelfId, &IndexQuery::add_block_handle, std::move(handle), request.top, std::move(promise));
        }
      });
      td::actor::send_closure(db_, &RootDb::get_block_handle, request.id, std::move(P));
    }
  }

  void add_block_handle(ConstBlockHandle handle, bool top, td::Promise<td::Unit> promise) {
    walk_.add_handle(std::move(handle), top);
    promise.set_result(td::Unit());
  }

  void fetch_block_data_states() {
    auto P = td::PromiseCreator::lambda([SelfId = actor_id(this)](td::Result<td::Unit> R) {
      if (R.is_error()) {
        td::actor::send_closure(SelfId, &IndexQuery::error, R.move_as_error());
      } else {
        td::actor::send_closure(SelfId, &IndexQuery::finish);
      }
    });

    td::MultiPromise mp;
    auto ig = mp.init_guard();
    ig.add_promise(std::move(P));

    for (const auto& read : walk_.reads()) {
      auto P = td::PromiseCreator::lambda([SelfId = actor_id(this), read, promise = ig.get_promise()](td::Result<schema::BlockDataState> R) mutable {
        if (R.is_error()) {
          promise.set_error(R.move_as_error_prefix(PSTRING() << read.handle->id().to_str() << ": "));
        } else {
          td::actor::send_closure(SelfId, &IndexQuery::got_shard_block, R.move_as_ok(), read.top, read.in_diff, std::move(promise));
        }
      });
      td::actor::create_actor<GetBlockDataState>("getblockdatastate", db_, read.handle, std::move(P), read.need_data).release();
    }
  }

  void got_shard_block(schema::BlockDataState block_data_state, bool top, bool in_diff, td::Promise<td::Unit> promise) {
    if (top) {
      result_.shard_blocks_.push_back(block_data_state);
    }
    if (in_diff) {
      result_.shard_blocks_diff_.push_back(std::move(block_data_state));
    }
    promise.set_result(td::Unit());
  }

  void finish() {
    // LOG(INFO) << "For seqno " << mc_seqno_ << " got " << result_.shard_blocks_.size() << " shard blocks and " << result_.shard_blocks_diff_.size() << " shard blocks diff";
    promise_.set_value(std::move(result_));
    g_statistics.record_time(FETCH_SEQNO, timer_.elapsed() * 1e3);
    stop();
  }

  void error(td::Status error) {
    promise_.set_error(std::move(error));
    g_statistics.record_count(SEQNO_FETCH_ERROR);
    stop();
  }
};

//
// DbScanner
//
void DbScanner::start_up() {
  auto opts = ton::validator::ValidatorManagerOptions::create(
        ton::BlockIdExt{ton::masterchainId, ton::shardIdAll, 0, ton::RootHash::zero(), ton::FileHash::zero()},
        ton::BlockIdExt{ton::masterchainId, ton::shardIdAll, 0, ton::RootHash::zero(), ton::FileHash::zero()});
  opts.write().set_max_open_archive_files(500);
  const bool use_v2 = celldb_version_ == CellDbVersion::V2;
  opts.write().set_celldb_v2(use_v2);
  // V2 reads the configured value even when raising it to its minimum.
  if (use_v2 || celldb_cache_size_ != 0) {
    opts.write().set_celldb_cache_size(celldb_cache_size_);
  }
  if (mode_ == dbs_secondary) {
    CHECK(secondary_working_dir_.has_value());
    opts.write().set_secondary_working_dir(secondary_working_dir_.value());
    const auto archive_slice_catch_up_interval = catch_up_interval_ > 1.0f ? catch_up_interval_ : 1.0f;
    opts.write().set_secondary_catch_up_interval(archive_slice_catch_up_interval);
  }
  auto mode = mode_ == dbs_readonly ? td::DbOpenMode::db_readonly : td::DbOpenMode::db_secondary;
  db_ = td::actor::create_actor<ton::validator::RootDb>("db", td::actor::ActorId<ton::validator::ValidatorManager>(), db_root_, std::move(opts), mode);

  alarm_timestamp() = td::Timestamp::in(catch_up_interval_);
}

void DbScanner::get_last_mc_seqno(td::Promise<ton::BlockSeqno> promise) {
  td::actor::send_closure(db_, &RootDb::get_max_masterchain_seqno, force_catch_up_on_get_max_seqno_,
                          std::move(promise));
}

void DbScanner::get_oldest_mc_seqno(td::Promise<ton::BlockSeqno> promise) {
  td::actor::send_closure(db_, &RootDb::get_min_masterchain_seqno, std::move(promise));
}

void DbScanner::get_mc_block_handle(ton::BlockSeqno seqno, td::Promise<ton::validator::ConstBlockHandle> promise) {
  td::actor::send_closure(db_, &RootDb::get_block_by_seqno, ton::AccountIdPrefixFull(ton::masterchainId, ton::shardIdAll), seqno, std::move(promise));
}

void DbScanner::get_cell_db_reader(td::Promise<std::shared_ptr<vm::CellDbReader>> promise) {
  td::actor::send_closure(db_, &RootDb::get_cell_db_reader, std::move(promise));
}

void DbScanner::iterate_temp_block_handles(std::function<void(const ton::validator::BlockHandleInterface&)> f) {
  td::actor::send_closure(db_, &RootDb::iterate_temp_block_handles, std::move(f));
}

void DbScanner::fetch_block_by_id(ton::BlockIdExt block_id, td::Promise<schema::BlockDataState> promise) {
  auto P = td::PromiseCreator::lambda(
      [SelfId = actor_id(this), this, promise = std::move(promise)](td::Result<ton::validator::BlockHandle> R) mutable {
        if (R.is_error()) {
          promise.set_error(R.move_as_error());
          return;
        }
        td::actor::create_actor<GetBlockDataState>("getblockdatastate-single", db_.get(), R.move_as_ok(),
                                                   std::move(promise))
            .release();
  });
  td::actor::send_closure(db_, &RootDb::get_block_handle, block_id, std::move(P));
}

void DbScanner::request_catch_up(td::Promise<td::Unit> promise, CatchUpMode mode) {
  if (mode_ == dbs_readonly || db_.empty()) {
    promise.set_error(td::Status::Error("cannot catch up in readonly mode"));
    return;
  }
  CatchUpRequest request{std::move(promise), mode};
  if (catch_up_in_progress_) {
    pending_catch_up_requests_.push_back(std::move(request));
    return;
  }
  catch_up_requests_.push_back(std::move(request));
  start_catch_up_with_primary();
}

void DbScanner::start_catch_up_with_primary() {
  if (catch_up_in_progress_ || catch_up_requests_.empty()) {
    return;
  }
  auto mode = catch_up_requests_.front().mode;
  for (const auto& request : catch_up_requests_) {
    auto next_mode = strongest_catch_up_mode(mode, request.mode);
    if (next_mode != mode) {
      mode = next_mode;
    }
  }
  catch_up_in_progress_ = true;
  auto R = td::PromiseCreator::lambda([SelfId = actor_id(this), timer = td::Timer{}](td::Result<td::Unit> R) mutable {
    auto elapsed_ms = timer.elapsed() * 1e3;
    td::actor::send_closure(SelfId, &DbScanner::catch_up_finished, std::move(R), elapsed_ms);
  });
  td::actor::send_closure(db_, &RootDb::try_catch_up_with_primary, mode, std::move(R));
}

void DbScanner::catch_up_finished(td::Result<td::Unit> result, double elapsed_ms) {
  catch_up_in_progress_ = false;
  g_statistics.record_time(CATCH_UP_WITH_PRIMARY, elapsed_ms);

  auto requests = std::move(catch_up_requests_);
  catch_up_requests_.clear();

  if (result.is_error()) {
    auto error = result.move_as_error();
    auto error_message = error.to_string();
    for (auto& request : requests) {
      request.promise.set_error(td::Status::Error(error_message));
    }
  } else {
    is_ready_ = true;
    for (auto& request : requests) {
      request.promise.set_value(td::Unit());
    }
  }

  if (!pending_catch_up_requests_.empty()) {
    catch_up_requests_ = std::move(pending_catch_up_requests_);
    pending_catch_up_requests_.clear();
    start_catch_up_with_primary();
  }
}

CatchUpMode DbScanner::strongest_catch_up_mode(CatchUpMode left, CatchUpMode right) {
  if (left == CatchUpMode::Force || right == CatchUpMode::Force) {
    return CatchUpMode::Force;
  }
  if (left == CatchUpMode::Throttled || right == CatchUpMode::Throttled) {
    return CatchUpMode::Throttled;
  }
  return CatchUpMode::None;
}

void DbScanner::fetch_seqno(std::uint32_t mc_seqno, td::Promise<schema::MasterchainBlockDataState> promise) {
  fetch({mc_seqno, db_scanner::FetchMode::Full}, std::move(promise));
}

void DbScanner::fetch_seqno_for_index(std::uint32_t mc_seqno, td::Promise<schema::MasterchainBlockDataState> promise) {
  fetch({mc_seqno, db_scanner::FetchMode::Index}, std::move(promise));
}

void DbScanner::fetch(db_scanner::PendingQueries::Key key, td::Promise<schema::MasterchainBlockDataState> promise) {
  if (!queries_.add(key, std::move(promise))) {
    return;
  }
  auto done = td::PromiseCreator::lambda([self = actor_id(this), key](td::Result<schema::MasterchainBlockDataState> result) {
    td::actor::send_closure(self, &DbScanner::fetch_finished, key, std::move(result));
  });
  td::actor::create_actor<IndexQuery>("indexquery", key.first, key.second, db_.get(), std::move(done)).release();
}

void DbScanner::fetch_finished(db_scanner::PendingQueries::Key key, td::Result<schema::MasterchainBlockDataState> result) {
  queries_.finish(key, std::move(result));
}

void DbScanner::alarm() {
  if (mode_ == dbs_readonly) {
    return;
  }
  alarm_timestamp() = td::Timestamp::in(catch_up_interval_);
  if (db_.empty()) {
    return;
  }

  auto P = td::PromiseCreator::lambda([SelfId = actor_id(this)](td::Result<td::Unit> R) {
    // Teardown may drop an in-flight periodic catch-up promise. Check failures
    // only while the scanner is alive; messages to a stopped actor are discarded.
    td::actor::send_lambda(SelfId, [R = std::move(R)]() mutable { R.ensure(); });
  });

  request_catch_up(std::move(P), CatchUpMode::Throttled);
}
