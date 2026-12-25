#pragma once
#include <functional>
#include <map>
#include <queue>
#include <set>
#include <utility>
#include <vector>
#include "validator/manager-disk.h"
#include "validator/db/rootdb.hpp"

#include "IndexData.h"
#include "DataParser.h"

enum ScannerMode { dbs_readonly, dbs_secondary };
enum class CellDbVersion { V1, V2 };

namespace db_scanner {

enum class FetchMode { Full, Index };

// All tops are queued before the first round. Split branches can lead back to
// the same predecessor, so deduplicate by block ID before asking RootDb.
class ShardBlockWalk {
 public:
  struct Request {
    ton::BlockIdExt id;
    bool top;
  };
  struct Read {
    ton::validator::ConstBlockHandle handle;
    bool top;
    bool in_diff;
    bool need_data;
  };

  ShardBlockWalk(ton::BlockSeqno seqno, FetchMode mode) : seqno_(seqno), mode_(mode) {}
  void add_top(const ton::BlockIdExt& id) { enqueue(id, true); }
  std::vector<Request> take_pending() { return std::exchange(pending_, {}); }
  void add_handle(ton::validator::ConstBlockHandle handle, bool top);
  const std::vector<Read>& reads() const { return reads_; }

 private:
  void enqueue(const ton::BlockIdExt& id, bool top);
  ton::BlockSeqno seqno_;
  FetchMode mode_;
  std::set<ton::BlockIdExt> seen_;
  std::vector<Request> pending_;
  std::vector<Read> reads_;
};

// Owned by one DbScanner actor. Only requests for the same finalized MC
// snapshot and the same set of block bodies may share an IndexQuery.
class PendingQueries {
 public:
  using Key = std::pair<ton::BlockSeqno, FetchMode>;
  bool add(Key key, td::Promise<schema::MasterchainBlockDataState> promise);
  void finish(Key key, td::Result<schema::MasterchainBlockDataState> result);

 private:
  std::map<Key, std::vector<td::Promise<schema::MasterchainBlockDataState>>> waiters_;
};

}  // namespace db_scanner

class DbScanner: public td::actor::Actor {
private:
  std::string db_root_;
  ScannerMode mode_;
  std::optional<std::string> secondary_working_dir_;
  float catch_up_interval_;
  bool force_catch_up_on_get_max_seqno_;
  td::uint64 celldb_cache_size_;
  CellDbVersion celldb_version_;
  bool is_ready_ = false;
  ton::BlockSeqno last_known_seqno_{0};
  bool catch_up_in_progress_{false};
  struct CatchUpRequest {
    td::Promise<td::Unit> promise;
    ton::validator::CatchUpMode mode{ton::validator::CatchUpMode::Force};
  };
  std::vector<CatchUpRequest> catch_up_requests_;
  std::vector<CatchUpRequest> pending_catch_up_requests_;
  db_scanner::PendingQueries queries_;

  td::actor::ActorOwn<ton::validator::ValidatorManagerInterface> validator_manager_;
  td::actor::ActorOwn<ton::validator::RootDb> db_;
public:
  DbScanner(std::string db_root, ScannerMode mode, std::optional<std::string> secondary_working_dir = std::nullopt,
            float catch_up_interval = 1.0, bool force_catch_up_on_get_max_seqno = true,
            td::uint64 celldb_cache_size = 0, CellDbVersion celldb_version = CellDbVersion::V1)
    : db_root_(db_root), mode_(mode), secondary_working_dir_(secondary_working_dir),
      catch_up_interval_(catch_up_interval), force_catch_up_on_get_max_seqno_(force_catch_up_on_get_max_seqno),
      celldb_cache_size_(celldb_cache_size), celldb_version_(celldb_version) {}

  void start_up() override;
  void alarm() override;

  void set_catch_up_interval(float interval) {
    catch_up_interval_ = interval;
  }
  void fetch_seqno(std::uint32_t mc_seqno, td::Promise<schema::MasterchainBlockDataState> promise);
  // Unchanged shard tops carry only handle and block_state. Every entry of
  // shard_blocks_diff_ still includes block_data, including the MC block.
  void fetch_seqno_for_index(std::uint32_t mc_seqno, td::Promise<schema::MasterchainBlockDataState> promise);
  void get_last_mc_seqno(td::Promise<ton::BlockSeqno> promise);
  void get_oldest_mc_seqno(td::Promise<ton::BlockSeqno> promise);
  void get_mc_block_handle(ton::BlockSeqno seqno, td::Promise<ton::validator::ConstBlockHandle> promise);
  void get_cell_db_reader(td::Promise<std::shared_ptr<vm::CellDbReader>> promise);
  void iterate_temp_block_handles(std::function<void(const ton::validator::BlockHandleInterface&)> f);
  void fetch_block_by_id(ton::BlockIdExt block_id, td::Promise<schema::BlockDataState> promise);
  void request_catch_up(td::Promise<td::Unit> promise,
                        ton::validator::CatchUpMode mode = ton::validator::CatchUpMode::Force);
private:
  void fetch(db_scanner::PendingQueries::Key key, td::Promise<schema::MasterchainBlockDataState> promise);
  void fetch_finished(db_scanner::PendingQueries::Key key, td::Result<schema::MasterchainBlockDataState> result);
  void start_catch_up_with_primary();
  void catch_up_finished(td::Result<td::Unit> result, double elapsed_ms);
  static ton::validator::CatchUpMode strongest_catch_up_mode(ton::validator::CatchUpMode left,
                                                             ton::validator::CatchUpMode right);
};

struct BlockIdExtHasher {
    std::size_t operator()(const ton::BlockIdExt& k) const {
        return std::hash<std::string>()(k.to_str());
    }
};
