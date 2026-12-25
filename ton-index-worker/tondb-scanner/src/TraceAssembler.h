#pragma once
#include "msgpack-utils.h"
#include "IndexData.h"


struct Bits256Hasher {
  std::size_t operator()(const td::Bits256& k) const {
    std::size_t seed = 0;
    for(const auto& el : k.as_array()) {
        seed ^= std::hash<td::uint8>{}(el) + 0x9e3779b9 + (seed << 6) + (seed >> 2);
    }
    return seed;
  }
};

struct TraceEdgeImpl {
    using Type = schema::TraceEdge::Type;

    td::Bits256 trace_id;
    td::Bits256 msg_hash;
    uint64_t msg_lt;
    std::optional<td::Bits256> left_tx;
    std::optional<td::Bits256> right_tx;

    Type type{Type::ord};
    bool incomplete{false};
    bool broken{false};
    
    // methods
    schema::TraceEdge to_schema() const;

    MSGPACK_DEFINE(trace_id, msg_hash, msg_lt, left_tx, right_tx, type, incomplete, broken);
};
MSGPACK_ADD_ENUM(TraceEdgeImpl::Type);

struct TraceImpl;
using TraceImplPtr = std::shared_ptr<TraceImpl>;
struct TraceImpl {
    using State = schema::Trace::State;

    td::Bits256 trace_id;
    block::StdAddress root_account;

    // info
    std::optional<td::Bits256> external_hash;
    std::optional<td::Bits256> external_hash_norm;
    ton::BlockSeqno mc_seqno_start;
    ton::BlockSeqno mc_seqno_end;

    uint64_t start_lt;
    uint32_t start_utime;

    uint64_t end_lt{0};
    uint32_t end_utime{0};

    State state{State::pending};

    size_t pending_edges{0};
    size_t edges{0};
    size_t nodes{0};

    // methods
    TraceImpl() {}
    TraceImpl(ton::BlockSeqno seqno, const schema::Transaction &tx) :
        trace_id(tx.hash), root_account(tx.account),
        external_hash((tx.in_msg.has_value() ? std::optional<td::Bits256>(tx.in_msg.value().hash) : std::nullopt)),
        external_hash_norm(tx.in_msg.has_value() ? tx.in_msg->hash_norm : std::nullopt),
        mc_seqno_start(seqno), mc_seqno_end(seqno), start_lt(tx.lt), start_utime(tx.now), end_lt(tx.lt), end_utime(tx.now),
        state(State::pending), nodes(1) {}
    
    schema::Trace to_schema() const;

    MSGPACK_DEFINE(trace_id, root_account, external_hash, external_hash_norm, mc_seqno_start, mc_seqno_end,
                   start_lt, start_utime, end_lt, end_utime, state, pending_edges, edges, nodes);
};
MSGPACK_ADD_ENUM(TraceImpl::State);

using PendingTraceMap = std::unordered_map<td::Bits256, TraceImplPtr, Bits256Hasher>;
using PendingEdgeMap = std::unordered_map<td::Bits256, TraceEdgeImpl, Bits256Hasher>;

struct RestoredState {
    ton::BlockSeqno seqno{0};
    PendingTraceMap pending_traces;
    PendingEdgeMap pending_edges;
    bool needs_resave{false};
};

struct PendingSummary {
    ton::BlockSeqno seqno{0};
    std::size_t total{0};
    std::size_t healthy{0};
    std::uint32_t oldest_healthy{UINT32_MAX};
    std::vector<td::Bits256> capped;
    std::vector<td::Bits256> pending_ids;
};

PendingSummary summarize_pending(const PendingTraceMap &pending_traces, std::size_t cap,
                                 std::uint32_t floor, bool collect_ids);

// A snapshot owns values: the assembler may mutate or erase any live trace
// while the background writer is serializing the previous block.
struct TraceSnapshot {
    std::vector<TraceImpl> traces;
    std::vector<TraceEdgeImpl> edges;
    std::size_t healthy{0};
    std::uint32_t oldest_healthy{UINT32_MAX};

    TraceSnapshot(const PendingTraceMap &pending_traces, const PendingEdgeMap &pending_edges);
    std::string pack() const;
};

// Only one writer may touch the snapshot directory. A successful write and
// collection of the progress anchor have separate retry conditions.
class TraceSnapshotProgress {
public:
    struct Work {
        ton::BlockSeqno seqno;
        ton::BlockSeqno floor;
        bool write;
    };
    std::optional<Work> begin(ton::BlockSeqno expected_seqno, ton::BlockSeqno floor);
    void finish(bool write_ok, bool gc_ok);
    void reset(std::optional<ton::BlockSeqno> restored = std::nullopt);

private:
    std::optional<ton::BlockSeqno> saved_seqno_;
    std::optional<ton::BlockSeqno> collected_floor_;
    std::optional<Work> in_flight_;
    bool invalidated_{false};
};

std::string pack_state(const PendingTraceMap &pending_traces, const PendingEdgeMap &pending_edges);
td::Status save_state(const std::string &db_path, ton::BlockSeqno seqno, const std::string &packed);
td::Status gc_states(const std::string &db_path, size_t keep_last, ton::BlockSeqno floor);
td::Result<RestoredState> read_state(const std::string &db_path, ton::BlockSeqno seqno);


class TraceAssembler: public td::actor::Actor {
public:
    // History and classification use counts and the linked transaction messages.
    enum class EdgeMode { counts, details };

private:
    struct Task {
        ton::BlockSeqno seqno_;
        ParsedBlockPtr block_;
        td::Promise<ParsedBlockPtr> promise_;
    };

    std::string db_path_;
    bool persist_state_;
    EdgeMode edge_mode_;
    TraceSnapshotProgress snapshots_;
    std::uint64_t persist_errors_{0};
    ton::BlockSeqno gc_floor_{0};
    ton::BlockSeqno expected_seqno_{0};
    std::map<ton::BlockSeqno, Task> queue_;
    size_t broken_count_{0};

    PendingTraceMap pending_traces_;
    PendingEdgeMap pending_edges_;
    RestoredState preloaded_;
public:
    TraceAssembler(std::string db_path, bool persist_state = true, EdgeMode edge_mode = EdgeMode::counts);
    void set_gc_floor(ton::BlockSeqno floor) { gc_floor_ = floor; }
    void start_persisting(ton::BlockSeqno floor);
    std::shared_ptr<const TraceSnapshot> capture_snapshot() const;
    void state_saved(td::Status write_status, td::Status gc_status);
    
    void assemble(ton::BlockSeqno mc_seqno, ParsedBlockPtr mc_block_, td::Promise<ParsedBlockPtr> promise);
    
    td::Result<ton::BlockSeqno> restore_state(ton::BlockSeqno expected_seqno);
    td::Result<PendingSummary> preload_state(ton::BlockSeqno seqno, std::size_t cap, std::uint32_t floor);
    void install_preloaded();
    void discard_preloaded() { preloaded_ = {}; }
    void reset_state();
    void set_expected_seqno(ton::BlockSeqno expected_seqno);
    void start_up() override;
    void alarm() override;
private:
    using BlockEdges = std::unordered_map<td::Bits256, std::vector<schema::TraceEdge>, Bits256Hasher>;
    void install_state(RestoredState state);
    void process_queue();
    void process_block(ton::BlockSeqno seqno, ParsedBlockPtr block);
    void process_transaction(ton::BlockSeqno seqno, schema::Transaction &tx, BlockEdges *details);
};
