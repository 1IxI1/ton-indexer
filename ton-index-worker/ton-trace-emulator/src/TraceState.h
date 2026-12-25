#pragma once

#include <compare>
#include <cstdint>
#include <memory>
#include <set>
#include <string>
#include <string_view>
#include <vector>

#include "TraceStateMap.h"

enum class TraceStateFinality : std::uint8_t {
    Emulated = 0,
    Confirmed = 1,
    Finalized = 2,
};

struct TraceStateIndexRef {
    std::string index_key;
    std::string member;
    std::uint64_t score{0};

    auto operator<=>(const TraceStateIndexRef&) const = default;
};

struct TraceStateNode {
    std::string key;
    TraceStateFinality finality{TraceStateFinality::Emulated};
    std::string fingerprint;
    std::shared_ptr<const std::string> serialized;
    // Standalone transaction BOC used to build immutable classifier snapshots.
    // Unlike transaction cells from BlockData, these bytes remain valid after
    // the source block and its lazy cell database have been released.
    std::shared_ptr<const std::string> transaction_boc;
    std::int32_t workchain{0};
    std::uint32_t mc_seqno{0};
    std::vector<std::string> child_keys;
    // External-out messages have no receiving transaction and do not keep a trace open.
    std::vector<std::string> internal_child_keys;
    std::vector<TraceStateIndexRef> index_refs;

    // The transaction hash is the first component of the serialization fingerprint;
    // finality and block metadata may change without changing the execution.
    std::string_view transaction_hash() const {
        return std::string_view(fingerprint).substr(0, fingerprint.find(':'));
    }

    bool operator==(const TraceStateNode&) const = default;
};

// Nodes are a flat representation of one incoming trace subtree. child_keys may
// refer to messages which have no node in this update.
struct TraceStateUpdate {
    std::string root_key;
    std::vector<TraceStateNode> nodes;
};

struct TraceStateDelta {
    // All collections are sorted, making Redis writes and tests deterministic.
    std::vector<std::string> removed_node_keys;
    std::vector<TraceStateNode> upserted_nodes;
    std::vector<TraceStateIndexRef> removed_index_refs;
    std::vector<TraceStateIndexRef> added_index_refs;

    bool empty() const;
};

struct TraceStateChange;

// One journal spans all fragments of an update, including detached branches.
using TraceStateJournal = std::set<std::string>;

class TraceState {
public:
    using Nodes = TraceStateMap<std::string, TraceStateNode>;

    // Copies of a state share immutable entries. Only touched pages become
    // private while the fragments are applied.
    // previous_root_key is supplied only when replacing the canonical root,
    // whose raw message hash may differ from update.root_key.
    void apply_update(TraceStateUpdate update, const std::string& previous_root_key = {},
                      TraceStateJournal* journal = nullptr);

    // Inserts/replaces already accepted nodes without pruning. Promotion
    // validates that only finality changes before calling this method.
    TraceStateChange upsert_nodes(std::vector<TraceStateNode> nodes) const;

    // Replaces this object with the resulting state of a prepared change.
    void apply(TraceStateChange&& change) noexcept;

    // Computes the exact Redis-facing delta from this state to resulting.
    TraceStateDelta delta_to(const TraceState& resulting, const TraceStateJournal* journal = nullptr) const;

    const TraceStateNode* find(const std::string& key) const;
    const Nodes& nodes() const { return nodes_; }

private:
    Nodes nodes_;
    TraceStateMap<TraceStateIndexRef, std::size_t> index_counts_;

    void replace(const std::string& key, TraceStateNode* next, TraceStateJournal* journal);
};

struct TraceStateChange {
    TraceStateDelta delta;
    TraceState resulting_nodes;
};
