#include <algorithm>
#include <filesystem>
#include <map>
#include <sstream>
#include <stdexcept>
#include <unordered_set>
#include <utility>
#include "TraceAssembler.h"
#include "td/utils/JsonBuilder.h"
#include "td/utils/filesystem.h"
#include "td/utils/port/path.h"
#include "common/delay.h"
#include "convert-utils.h"
#include "Statistics.h"

namespace fs = std::filesystem;

PendingSummary summarize_pending(const PendingTraceMap &pending_traces, std::size_t cap,
                                 std::uint32_t floor, bool collect_ids) {
    PendingSummary summary;
    summary.total = pending_traces.size();
    for (const auto &[id, t] : pending_traces) {
        if (!t) {
            continue;
        }
        if (t->state != TraceImpl::State::broken) {
            if (collect_ids) {
                summary.pending_ids.push_back(t->trace_id);
            }
            if (t->nodes <= cap) {
                ++summary.healthy;
                if (t->mc_seqno_start >= floor) {
                    summary.oldest_healthy = std::min(summary.oldest_healthy, t->mc_seqno_start);
                }
            }
        }
        if (collect_ids && t->nodes > cap) {
            summary.capped.push_back(t->trace_id);
        }
    }
    if (collect_ids) {
        std::sort(summary.pending_ids.begin(), summary.pending_ids.end());
    }
    return summary;
}

schema::TraceEdge TraceEdgeImpl::to_schema() const {
    schema::TraceEdge result;
    result.trace_id = trace_id;
    result.msg_hash = msg_hash;
    result.msg_lt = msg_lt;
    result.left_tx = left_tx;
    result.right_tx = right_tx;
    result.type = type;
    result.incomplete = incomplete;
    result.broken = broken;
    return result;
}

schema::Trace TraceImpl::to_schema() const {
    schema::Trace result;
    result.trace_id = trace_id;
    result.root_account = root_account;
    result.external_hash = external_hash;
    result.external_hash_norm = external_hash_norm;
    result.mc_seqno_start = mc_seqno_start;
    result.mc_seqno_end = mc_seqno_end;
    result.start_lt = start_lt;
    result.start_utime = start_utime;
    result.end_lt = end_lt;
    result.end_utime = end_utime;
    result.state = state;
    result.pending_edges_ = pending_edges;
    result.edges_ = edges;
    result.nodes_ = nodes;
    return result;
}

TraceAssembler::TraceAssembler(std::string db_path, bool persist_state, EdgeMode edge_mode) :
        db_path_(std::move(db_path)), persist_state_(persist_state), edge_mode_(edge_mode) {
    if (persist_state_) {
        td::mkdir(db_path_).ensure();
    }
}

void TraceAssembler::start_up() {
    if (persist_state_) {
        alarm_timestamp() = td::Timestamp::in(10.0);
    }
}

void TraceAssembler::start_persisting(ton::BlockSeqno floor) {
    if (persist_state_) {
        gc_floor_ = floor;
        return;
    }
    if (auto S = td::mkdir(db_path_); S.is_error()) {
        ++persist_errors_;
        LOG(ERROR) << "TraceAssembler cannot create " << db_path_ << ": " << S.move_as_error()
                   << "; continuing without snapshots";
        return;
    }
    gc_floor_ = floor;
    persist_state_ = true;
    alarm_timestamp() = td::Timestamp::in(10.0);
    LOG(INFO) << "TraceAssembler snapshots enabled, gc floor " << floor;
}

td::Status gc_states(const std::string &db_path, size_t keep_last, ton::BlockSeqno floor) {
    td::Timer timer;
    try {
        std::map<int, fs::path, std::greater<int>> fileMap;

        for (const auto& entry : fs::directory_iterator(db_path)) {
            if (fs::is_regular_file(entry.status())) {
                auto filename = entry.path().stem().string();
                auto extension = entry.path().extension().string();

                if (extension == ".tastate") {
                    try {
                        int seqno = std::stoi(filename);
                        fileMap[seqno] = entry.path();
                    } catch (const std::exception& e) {
                        LOG(ERROR) << "Error reading seqno of trace assembler state " << entry.path().string();
                    }
                }
            }
        }

        int anchor = -1;
        for (const auto &[seqno, path] : fileMap) {
            if (static_cast<std::int64_t>(seqno) <= static_cast<std::int64_t>(floor)) {
                anchor = seqno;
                break;
            }
        }
        size_t count = 0;
        for (const auto &[seqno, filepath] : fileMap) {
            if (count < keep_last) {
                ++count;
                LOG(DEBUG) << "Keeping state: " << filepath.string();
                continue;
            }
            if (seqno == anchor) {
                LOG(DEBUG) << "Keeping progress anchor state: " << filepath.string();
                continue;
            }
            fs::remove(filepath);
            LOG(DEBUG) << "Deleting old state: " << filepath.string();
        }
        g_statistics.record_time(TRACE_ASSEMBLER_GC_STATE, timer.elapsed() * 1e6);
        return td::Status::OK();
    } catch (const std::exception &e) {
        return td::Status::Error(PSLICE() << "gc_states: " << e.what());
    }
}

TraceSnapshot::TraceSnapshot(const PendingTraceMap &pending_traces, const PendingEdgeMap &pending_edges) {
    traces.reserve(pending_traces.size());
    edges.reserve(pending_edges.size());
    for (const auto &[id, trace] : pending_traces) {
        traces.push_back(*trace);
        if (trace->state != TraceImpl::State::broken) {
            ++healthy;
            oldest_healthy = std::min(oldest_healthy, trace->mc_seqno_start);
        }
    }
    for (const auto &[hash, edge] : pending_edges) {
        edges.push_back(edge);
    }
}

std::string TraceSnapshot::pack() const {
    // Keep the two consecutive MessagePack maps used by existing .tastate files.
    std::ostringstream buffer;
    buffer.exceptions(std::ios::badbit | std::ios::failbit);
    msgpack::packer<std::ostringstream> writer(buffer);
    if (traces.size() > UINT32_MAX || edges.size() > UINT32_MAX) {
        throw std::length_error("TraceAssembler snapshot exceeds the MessagePack map limit");
    }
    writer.pack_map(static_cast<std::uint32_t>(traces.size()));
    for (const auto &trace : traces) {
        writer.pack(trace.trace_id);
        writer.pack(trace);
    }
    writer.pack_map(static_cast<std::uint32_t>(edges.size()));
    for (const auto &edge : edges) {
        writer.pack(edge.msg_hash);
        writer.pack(edge);
    }
    return std::move(buffer).str();
}

std::string pack_state(const PendingTraceMap &pending_traces, const PendingEdgeMap &pending_edges) {
    return TraceSnapshot(pending_traces, pending_edges).pack();
}

td::Status save_state(const std::string &db_path, ton::BlockSeqno seqno, const std::string &packed) {
    return td::atomic_write_file(db_path + "/" + std::to_string(seqno) + ".tastate", packed);
}

std::optional<TraceSnapshotProgress::Work> TraceSnapshotProgress::begin(ton::BlockSeqno expected_seqno,
                                                                     ton::BlockSeqno floor) {
    if (expected_seqno == 0 || in_flight_) return std::nullopt;
    const auto seqno = expected_seqno - 1;
    const bool write = saved_seqno_ != seqno;
    if (!write && collected_floor_ == floor) return std::nullopt;
    invalidated_ = false;
    in_flight_ = Work{seqno, floor, write};
    return in_flight_;
}

void TraceSnapshotProgress::finish(bool write_ok, bool gc_ok) {
    if (!invalidated_ && write_ok) {
        if (in_flight_->write) saved_seqno_ = in_flight_->seqno;
        if (gc_ok) {
            collected_floor_ = in_flight_->floor;
        } else {
            collected_floor_.reset();
        }
    }
    in_flight_.reset();
}

void TraceSnapshotProgress::reset(std::optional<ton::BlockSeqno> restored) {
    // Keep the writer serialized even when its completion belongs to the old state.
    invalidated_ = in_flight_.has_value();
    saved_seqno_ = invalidated_ ? std::nullopt : restored;
    collected_floor_.reset();
}

std::shared_ptr<const TraceSnapshot> TraceAssembler::capture_snapshot() const {
    return std::make_shared<const TraceSnapshot>(pending_traces_, pending_edges_);
}

void TraceAssembler::alarm() {
    alarm_timestamp() = td::Timestamp::in(10.0);
    auto work = snapshots_.begin(expected_seqno_, gc_floor_);
    if (!work) return;

    td::Timer timer;
    std::shared_ptr<const TraceSnapshot> snapshot;
    if (work->write) {
        snapshot = capture_snapshot();
        LOG(INFO) << "Expected seqno: " << expected_seqno_
                  << " Pending traces: " << snapshot->traces.size()
                  << " Pending edges: " << snapshot->edges.size()
                  << " Broken traces: " << broken_count_
                  << " Nonbroken: " << snapshot->healthy << " Oldest nonbroken root: " << snapshot->oldest_healthy
                  << " Snapshot capture us: " << static_cast<std::uint64_t>(timer.elapsed() * 1e6)
                  << " Snapshot errors: " << persist_errors_;
    }
    ton::delay_action([db_path = db_path_, seqno = work->seqno, floor = work->floor,
                       snapshot = std::move(snapshot), timer = std::move(timer), self = actor_id(this)]() mutable {
        auto status = td::Status::OK();
        if (snapshot) {
            try {
                status = save_state(db_path, seqno, snapshot->pack());
            } catch (const std::exception &e) {
                status = td::Status::Error(PSLICE() << "Packing TraceAssembler state: " << e.what());
            }
            g_statistics.record_time(TRACE_ASSEMBLER_SAVE_STATE, timer.elapsed() * 1e6);
            snapshot.reset();
        }
        auto gc_status = status.is_ok() ? gc_states(db_path, 100, floor) : td::Status::OK();
        td::actor::send_closure(self, &TraceAssembler::state_saved, std::move(status), std::move(gc_status));
    }, td::Timestamp::now());
}

void TraceAssembler::state_saved(td::Status write_status, td::Status gc_status) {
    snapshots_.finish(write_status.is_ok(), gc_status.is_ok());
    if (write_status.is_error() || gc_status.is_error()) {
        ++persist_errors_;
        LOG(ERROR) << "TraceAssembler snapshot maintenance: " << (write_status.is_error() ? write_status : gc_status);
    }
}

void TraceAssembler::assemble(ton::BlockSeqno seqno, ParsedBlockPtr block, td::Promise<ParsedBlockPtr> promise) {
    if (seqno < expected_seqno_) {
        LOG(FATAL) << "TraceAssembler received seqno " << seqno << " that is lower than expected " << expected_seqno_;
        return;
    }
    queue_.emplace(seqno, Task{seqno, std::move(block), std::move(promise)});

    process_queue();
}

void TraceAssembler::set_expected_seqno(ton::BlockSeqno new_expected_seqno) { 
    expected_seqno_ = new_expected_seqno;
}

void TraceAssembler::reset_state() {
    pending_traces_.clear();
    pending_edges_.clear();
    broken_count_ = 0;
    snapshots_.reset();
}

void TraceAssembler::install_state(RestoredState state) {
    snapshots_.reset(state.needs_resave ? std::nullopt : std::optional{state.seqno});
    pending_traces_ = std::move(state.pending_traces);
    pending_edges_ = std::move(state.pending_edges);
    broken_count_ = 0;
}

td::Result<ton::BlockSeqno> TraceAssembler::restore_state(ton::BlockSeqno seqno) {
    TRY_RESULT(state, read_state(db_path_, seqno));
    const auto restored_seqno = state.seqno;
    install_state(std::move(state));
    return restored_seqno;
}

td::Result<PendingSummary> TraceAssembler::preload_state(ton::BlockSeqno seqno, std::size_t cap,
                                                       std::uint32_t floor) {
    TRY_RESULT(state, read_state(db_path_, seqno));
    preloaded_ = std::move(state);
    auto summary = summarize_pending(preloaded_.pending_traces, cap, floor, true);
    summary.seqno = preloaded_.seqno;
    return summary;
}

void TraceAssembler::install_preloaded() {
    install_state(std::exchange(preloaded_, RestoredState{}));
}

namespace {
void normalize_pending(RestoredState &state) {
    // Older snapshots also queued the already delivered input of a broken
    // root. Its descendants are still real sends and must keep the same ID.
    for (const auto &[id, trace] : state.pending_traces) {
        if (!trace || trace->trace_id != id) throw std::runtime_error("Invalid pending trace");
        trace->pending_edges = 0;
    }
    const auto removed_edges = std::erase_if(state.pending_edges, [&](const auto &item) {
        const auto &[hash, edge] = item;
        if (edge.msg_hash != hash) throw std::runtime_error("Invalid pending edge");
        const auto owner = state.pending_traces.find(edge.trace_id);
        if (!edge.left_tx || edge.right_tx || !edge.incomplete || owner == state.pending_traces.end()) {
            return true;
        }
        ++owner->second->pending_edges;
        return false;
    });
    const auto removed_traces = std::erase_if(state.pending_traces, [](const auto &item) {
        return item.second->pending_edges == 0;
    });
    state.needs_resave = removed_edges != 0 || removed_traces != 0;
}
}  // namespace

td::Result<RestoredState> read_state(const std::string &db_path, ton::BlockSeqno seqno) {
    std::map<int, fs::path, std::greater<int>> fileMap;
    try {
        for (const auto& entry : fs::directory_iterator(db_path)) {
            if (fs::is_regular_file(entry.status())) {
                auto filename = entry.path().stem().string();  // Get filename without extension
                auto extension = entry.path().extension().string();  // Get file extension

                if (extension == ".tastate") {
                    try {
                        int seqno = std::stoi(filename);
                        fileMap[seqno] = entry.path();
                    } catch (const std::exception& e) {
                        LOG(ERROR) << "Error reading seqno of trace assembler state " << entry.path().string();
                    }
                }
            }
        }
    } catch (const std::exception& e) {
        return td::Status::Error(PSLICE() << "Error while searching for TraceAssembler states: " << e.what());
    }

    for (const auto& [state_seqno, path] : fileMap) {
        LOG(INFO) << "Found TA state seqno: " << state_seqno << " - path: " << path.string() << '\n';
        if (state_seqno > seqno) {
            LOG(WARNING) << "Found trace assembler state " << state_seqno << " newer than requested " << seqno;
            continue;
        }
        auto buffer_r = td::read_file(path.string());
        if (buffer_r.is_error()) {
            LOG(ERROR) << "Failed to read trace assembler state file " << path.string() << ": " << buffer_r.move_as_error();
            continue;
        }
        auto buffer = buffer_r.move_as_ok();

        RestoredState state;
        state.seqno = static_cast<ton::BlockSeqno>(state_seqno);
        try {
            size_t offset = 0;
            msgpack::unpacked pending_traces_res;
            msgpack::unpack(pending_traces_res, buffer.data(), buffer.size(), offset);
            msgpack::object pending_traces_obj = pending_traces_res.get();

            msgpack::unpacked pending_edges_res;
            msgpack::unpack(pending_edges_res, buffer.data(), buffer.size(), offset);
            msgpack::object pending_edges_obj = pending_edges_res.get();

            pending_traces_obj.convert(state.pending_traces);
            pending_edges_obj.convert(state.pending_edges);
            normalize_pending(state);
        } catch (const std::exception &e) {
            LOG(ERROR) << "Failed to unpack state for seqno " << state_seqno << ": " << e.what();
            continue;
        }
        return state;
    }

    return td::Status::Error(ton::ErrorCode::warning, "TraceAssembler state not found");    
}


void TraceAssembler::process_queue() {
    auto it = queue_.find(expected_seqno_);
    while(it != queue_.end()) {
        td::Timer timer;
        process_block(it->second.seqno_, it->second.block_);
        g_statistics.record_time(TRACE_ASSEMBLER_PROCESS_BLOCK, timer.elapsed() * 1e6);
        it->second.promise_.set_result(it->second.block_);

        // block processed
        queue_.erase(it);

        expected_seqno_ += 1;
        it = queue_.find(expected_seqno_);
    }
}

void TraceAssembler::process_block(ton::BlockSeqno seqno, ParsedBlockPtr block) {
    // sort transactions by lt
    std::vector<std::reference_wrapper<schema::Transaction>> sorted_txs;
    for(auto& blk: block->blocks_) {
        for(auto& tx: blk.transactions) {
            sorted_txs.push_back(tx);
        }
    }
    std::sort(sorted_txs.begin(), sorted_txs.end(), [](auto& lhs, auto& rhs){
        if (lhs.get().lt != rhs.get().lt) {
            return lhs.get().lt < rhs.get().lt;
        }
        if (lhs.get().account.workchain != rhs.get().account.workchain) {
            return (lhs.get().account.workchain < rhs.get().account.workchain);
        }
        return (lhs.get().account.addr < rhs.get().account.addr);
    });

    std::optional<BlockEdges> details;
    if (edge_mode_ == EdgeMode::details) details.emplace();
    std::unordered_set<td::Bits256, Bits256Hasher> updated_traces;
    for (auto &tx : sorted_txs) {
        process_transaction(seqno, tx.get(), details ? &*details : nullptr);
        updated_traces.insert(tx.get().trace_id);
    }
    if (details) {
        // Same-block deliveries have already emitted their completed edge.
        // Only include sends from this block that are still outstanding.
        for (const auto &tx : sorted_txs) {
            for (const auto &msg : tx.get().out_msgs) {
                if (!msg.destination) continue;
                auto it = pending_edges_.find(msg.hash);
                if (it != pending_edges_.end() && it->second.left_tx == tx.get().hash) {
                    (*details)[it->second.trace_id].push_back(it->second.to_schema());
                }
            }
        }
    }
    block->traces_.reserve(block->traces_.size() + updated_traces.size());
    for (const auto &trace_id : updated_traces) {
        auto it = pending_traces_.find(trace_id);
        auto &trace = it->second;
        if (trace->pending_edges == 0 && trace->state != TraceImpl::State::broken) {
            trace->state = TraceImpl::State::complete;
        }
        auto &result = block->traces_.emplace_back(trace->to_schema());
        if (details) {
            auto edges = details->find(trace_id);
            if (edges != details->end()) result.edges = std::move(edges->second);
        }
        if (trace->pending_edges == 0) {
            pending_traces_.erase(it);
        }
    }
}

void TraceAssembler::process_transaction(ton::BlockSeqno seqno, schema::Transaction &tx, BlockEdges *details) {
    using Type = TraceEdgeImpl::Type;
    TraceImplPtr trace;
    auto incoming = tx.in_msg ? pending_edges_.find(tx.in_msg->hash) : pending_edges_.end();
    if (incoming != pending_edges_.end()) {
        trace = pending_traces_.at(incoming->second.trace_id);
        --trace->pending_edges;
        ++trace->edges;
        ++trace->nodes;
        if (details) {
            auto &edge = (*details)[trace->trace_id].emplace_back(incoming->second.to_schema());
            edge.right_tx = tx.hash;
            edge.incomplete = false;
        }
        pending_edges_.erase(incoming);
    } else {
        trace = std::make_shared<TraceImpl>(seqno, tx);
        if (tx.in_msg) {
            const auto &msg = *tx.in_msg;
            auto type = Type::ord;
            if (!msg.source) {
                type = Type::ext;
            } else if (*msg.source == "-1:0000000000000000000000000000000000000000000000000000000000000000") {
                type = Type::sys;
            }
            // An internal input without its sender is already delivered. Keep
            // the broken marker, but only outgoing messages can be pending.
            const bool broken = type == Type::ord;
            if (broken) {
                trace->state = TraceImpl::State::broken;
                ++broken_count_;
            } else {
                ++trace->edges;
            }
            if (details) {
                (*details)[trace->trace_id].push_back({trace->trace_id, msg.hash, msg.created_lt.value_or(0),
                                                       std::nullopt, tx.hash, type, broken, broken});
            }
        }
        pending_traces_.insert_or_assign(trace->trace_id, trace);
    }
    tx.trace_id = trace->trace_id;
    if (tx.in_msg) tx.in_msg->trace_id = trace->trace_id;
    trace->mc_seqno_end = std::max(trace->mc_seqno_end, seqno);
    trace->end_lt = std::max(trace->end_lt, tx.lt);
    trace->end_utime = std::max(trace->end_utime, tx.now);

    for (auto &msg : tx.out_msgs) {
        msg.trace_id = trace->trace_id;
        if (msg.destination) {
            ++trace->pending_edges;
            pending_edges_.insert_or_assign(msg.hash, TraceEdgeImpl{trace->trace_id, msg.hash,
                msg.created_lt.value_or(0), tx.hash, std::nullopt, Type::ord, true, false});
        } else {
            ++trace->edges;
            if (details) {
                (*details)[trace->trace_id].push_back({trace->trace_id, msg.hash, msg.created_lt.value_or(0),
                                                       tx.hash, std::nullopt, Type::logs, false, false});
            }
        }
    }
}
