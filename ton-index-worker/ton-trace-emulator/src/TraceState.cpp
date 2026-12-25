#include <algorithm>
#include <map>
#include <set>
#include <stdexcept>
#include <utility>

#include "TraceState.h"

namespace {

bool is_more_final(TraceStateFinality cached, TraceStateFinality incoming) {
    return cached > incoming;
}

void normalize_node(TraceStateNode& node) {
    if (node.key.empty()) {
        throw std::invalid_argument("TraceState node key must not be empty");
    }
    std::sort(node.index_refs.begin(), node.index_refs.end());
    node.index_refs.erase(
        std::unique(node.index_refs.begin(), node.index_refs.end()), node.index_refs.end());
}

std::map<std::string, TraceStateNode> normalize_update(TraceStateUpdate& update) {
    if (update.root_key.empty()) {
        throw std::invalid_argument("TraceState update root key must not be empty");
    }

    std::map<std::string, TraceStateNode> incoming;
    for (auto& node : update.nodes) {
        normalize_node(node);
        auto [_, inserted] = incoming.emplace(node.key, std::move(node));
        if (!inserted) {
            throw std::invalid_argument("TraceState update contains duplicate node keys");
        }
    }
    if (incoming.find(update.root_key) == incoming.end()) {
        throw std::invalid_argument("TraceState update does not contain its root node");
    }

    return incoming;
}

void collect_subtree(const TraceState& state, const std::string& root, std::set<std::string>& visited) {
    std::vector<std::string> pending{root};
    while (!pending.empty()) {
        auto key = std::move(pending.back());
        pending.pop_back();
        const auto* node = state.find(key);
        if (!node || !visited.insert(key).second) {
            continue;
        }
        pending.insert(pending.end(), node->child_keys.begin(), node->child_keys.end());
    }
}

void collect_detached(const TraceState& current, const TraceStateNode& node, std::set<std::string>& detached) {
    if (const auto* cached = current.find(node.key)) {
        for (const auto& child : cached->child_keys) {
            if (std::find(node.child_keys.begin(), node.child_keys.end(), child) == node.child_keys.end()) {
                collect_subtree(current, child, detached);
            }
        }
    }
}

}  // namespace

void TraceState::apply_update(TraceStateUpdate update, const std::string& previous_root_key,
                              TraceStateJournal* journal) {
    auto incoming = normalize_update(update);
    auto previous_root = find(previous_root_key.empty() ? update.root_key : previous_root_key);
    if (previous_root && is_more_final(previous_root->finality, incoming.at(update.root_key).finality)) {
        return;
    }

    std::set<std::string> detached;
    std::vector<std::string> pending{update.root_key};
    std::set<std::string> accepted;

    while (!pending.empty()) {
        auto key = std::move(pending.back());
        pending.pop_back();
        const auto& incoming_node = incoming.at(key);
        auto cached = find(key);
        if ((cached && is_more_final(cached->finality, incoming_node.finality)) || !accepted.insert(key).second) {
            continue;
        }

        if (key == update.root_key && !previous_root_key.empty() && previous_root_key != key) {
            collect_subtree(*this, previous_root_key, detached);
        }
        // Inspect all removed edges against the pre-fragment graph. An
        // earlier replacement must not change another node's old subtree.
        collect_detached(*this, incoming_node, detached);

        for (const auto& child_key : incoming_node.child_keys) {
            if (incoming.count(child_key) != 0) {
                pending.push_back(child_key);
            }
        }
    }

    for (const auto& key : accepted) {
        replace(key, &incoming.at(key), journal);
    }
    if (detached.empty()) {
        return;
    }
    // Keep shared descendants reachable through other branches, including
    // partial fragments outside the replaced subtree.
    std::set<std::string> retained;
    for (const auto& [key, _] : nodes_) {
        if (!detached.count(key) || key == update.root_key) {
            collect_subtree(*this, key, retained);
        }
    }
    for (const auto& key : detached) {
        if (!retained.count(key)) {
            replace(key, nullptr, journal);
        }
    }
}

bool TraceStateDelta::empty() const {
    return removed_node_keys.empty() && upserted_nodes.empty() && removed_index_refs.empty() &&
           added_index_refs.empty();
}

void TraceState::replace(const std::string& key, TraceStateNode* next, TraceStateJournal* journal) {
    const auto* previous = find(key);
    if (previous && next && *previous == *next) {
        return;
    }
    if (journal) {
        journal->insert(key);
    }
    if (!previous || !next || previous->index_refs != next->index_refs) {
        if (previous) {
            for (const auto& ref : previous->index_refs) {
                auto count = *index_counts_.find(ref);
                if (count == 1) {
                    index_counts_.erase(ref);
                } else {
                    index_counts_.set(ref, count - 1);
                }
            }
        }
        if (next) {
            for (const auto& ref : next->index_refs) {
                const auto* count = index_counts_.find(ref);
                index_counts_.set(ref, count ? *count + 1 : 1);
            }
        }
    }
    if (next) {
        nodes_.set(key, std::move(*next));
    } else {
        nodes_.erase(key);
    }
}

TraceStateChange TraceState::upsert_nodes(
    std::vector<TraceStateNode> nodes) const {
    TraceState result = *this;
    TraceStateJournal journal;
    for (auto& node : nodes) {
        normalize_node(node);
        auto [key, inserted] = journal.insert(node.key);
        if (!inserted) {
            throw std::invalid_argument(
                "TraceState upsert contains duplicate node keys");
        }
        result.replace(*key, &node, nullptr);
    }
    return {delta_to(result, &journal), std::move(result)};
}

void TraceState::apply(TraceStateChange&& change) noexcept {
    *this = std::move(change.resulting_nodes);
}

TraceStateDelta TraceState::delta_to(const TraceState& resulting, const TraceStateJournal* journal) const {
    TraceStateDelta delta;
    auto compare = [&](const std::string& key, const TraceStateNode* before, const TraceStateNode* after) {
        if (before == after || (before && after && *before == *after)) {
            return;
        }
        if (after) {
            delta.upserted_nodes.push_back(*after);
        } else {
            delta.removed_node_keys.push_back(key);
        }
        // A shared index member changes only on its first or last reference.
        if (before && after && before->index_refs == after->index_refs) {
            return;
        }
        if (before) {
            for (const auto& ref : before->index_refs) {
                if (!resulting.index_counts_.find(ref)) delta.removed_index_refs.push_back(ref);
            }
        }
        if (after) {
            for (const auto& ref : after->index_refs) {
                if (!index_counts_.find(ref)) delta.added_index_refs.push_back(ref);
            }
        }
    };
    if (journal) {
        for (const auto& key : *journal) {
            compare(key, find(key), resulting.find(key));
        }
    } else {
        // Independent snapshots need not have a common journal.
        for (const auto& [key, node] : nodes_) {
            if (!resulting.find(key)) compare(key, &node, nullptr);
        }
        for (const auto& [key, node] : resulting.nodes_) {
            compare(key, find(key), &node);
        }
    }
    for (auto* refs : {&delta.removed_index_refs, &delta.added_index_refs}) {
        std::sort(refs->begin(), refs->end());
        refs->erase(std::unique(refs->begin(), refs->end()), refs->end());
    }
    return delta;
}

const TraceStateNode* TraceState::find(const std::string& key) const {
    return nodes_.find(key);
}
