#include "FetchAccountFromShard.h"

#include "DataParser.h"
#include "Statistics.h"
#include "safe-parse.h"
#include "ParentAccountCache.h"

#include <future>
#include <mutex>
#include <stdexcept>

namespace {

using Account = std::optional<schema::AccountState>;

struct Shard {
    ton::ShardIdFull id;
    uint32_t gen_utime;
    td::Ref<vm::Cell> accounts;
};

struct ShardSlot {
    std::once_flag initialized;
    Shard shard;
};

Shard unpack_shard(const td::Ref<vm::Cell>& root) {
    block::gen::ShardStateUnsplit::Record state;
    if (root.is_null() || !tlb::unpack_cell(root, state)) {
        // call_once retries failed loads. The lookup's safe_parse guard converts
        // both this error and lazy cell exceptions to a retryable Status.
        throw std::runtime_error("Failed to unpack ShardStateUnsplit");
    }
    return {ton::ShardIdFull(block::ShardId(state.shard_id)), static_cast<uint32_t>(state.gen_utime), state.accounts};
}

td::Result<Shard> covering_shard(const AllShardStates& roots, const block::StdAddress& address,
                                 std::vector<ShardSlot>* slots = nullptr) {
    const auto prefix = ton::extract_addr_prefix(address.workchain, address.addr);
    for (size_t i = 0; i < roots.size(); ++i) {
        if (slots) {
            auto& slot = (*slots)[i];
            std::call_once(slot.initialized, [&] { slot.shard = unpack_shard(roots[i]); });
            if (ton::shard_contains(slot.shard.id, prefix)) return slot.shard;
        } else {
            auto shard = unpack_shard(roots[i]);
            if (ton::shard_contains(shard.id, prefix)) return shard;
        }
    }
    return td::Status::Error("Account not found in shards");
}

td::Result<Account> lookup_optional_impl(const Shard& shard, const block::StdAddress& address) {
    vm::AugmentedDictionary accounts_dict{
        vm::load_cell_slice_ref(shard.accounts), 256, block::tlb::aug_ShardAccounts
    };
    auto shard_account_csr = accounts_dict.lookup(address.addr);
    if (shard_account_csr.is_null()) return Account{};

    block::gen::ShardAccount::Record acc_info;
    if (!tlb::csr_unpack(std::move(shard_account_csr), acc_info)) {
        return td::Status::Error("Failed to unpack ShardAccount " + address.addr.to_hex());
    }
    switch (block::gen::t_Account.get_tag(vm::load_cell_slice(acc_info.account))) {
    case block::gen::Account::account_none: {
        block::gen::Account::Record_account_none none;
        if (!tlb::unpack_cell(acc_info.account, none)) return td::Status::Error("Invalid account_none");
        return Account{};
    }
    case block::gen::Account::account: {
        TRY_RESULT(account, ParseQuery::parse_account(acc_info.account, shard.gen_utime,
                                                     acc_info.last_trans_hash, acc_info.last_trans_lt));
        return Account{std::move(account)};
    }
    default:
        return td::Status::Error("Unknown account tag");
    }
}

td::Result<schema::AccountState> require_account(Account account) {
    if (!account) return td::Status::Error("Account not found in accounts_dict");
    return std::move(*account);
}

td::Result<Account> lookup_uncached(const Shard& shard, const block::StdAddress& address) {
    const auto start = std::chrono::steady_clock::now();
    auto result = safe_parse::guard("Shard account lookup", [&] { return lookup_optional_impl(shard, address); });
    g_statistics.record_time(LOOKUP_ACCOUNT,
        std::chrono::duration_cast<std::chrono::microseconds>(std::chrono::steady_clock::now() - start).count());
    return result;
}

size_t account_bytes(const Account& account) {
    if (!account) return 0;
    const auto& state = *account;
    constexpr size_t integer_bytes = sizeof(td::BigInt256) + 64;
    return state.account_status.capacity() + 1 + integer_bytes + state.balance.extra_currencies.size() *
        (sizeof(std::pair<const uint32_t, td::RefInt256>) + 4 * sizeof(void*) + integer_bytes);
}

}  // namespace

struct AccountLookupContext::Impl {
    const AllShardStates roots;
    std::vector<ShardSlot> shards;
    std::shared_ptr<ParentAccountCache> parents;
    std::shared_ptr<const ParentAccountView> view;
    std::shared_ptr<vm::CellDbReader> reader;
    // Header/decoded-value budget plus an entry cap. Lazy code/data references
    // live only as long as this MC's already-retained shard-state snapshot.
    memo::Cache<block::StdAddress, Account> cache{4 * 1024 * 1024, 1024};
    std::mutex mutex;
    std::unordered_map<block::StdAddress, std::vector<td::Promise<schema::AccountState>>> pending;
    uint64_t coalesced = 0;

    explicit Impl(AllShardStates value) : roots(std::move(value)), shards(roots.size()) {}

    td::Result<Account> load(const block::StdAddress& address) {
        TRY_RESULT(shard, covering_shard(roots, address, &shards));
        if (!parents || !view || !reader) return lookup_uncached(shard, address);

        // The inter-block cache only accepts real accounts. Keep a dictionary
        // miss local to this snapshot and never infer absence from an error.
        bool absent = false;
        auto result = parents->lookup(*view, address, reader, [&]() -> td::Result<schema::AccountState> {
            TRY_RESULT(account, lookup_uncached(shard, address));
            absent = !account;
            return require_account(std::move(account));
        });
        if (absent) return Account{};
        TRY_RESULT(value, std::move(result));
        value.timestamp = shard.gen_utime;
        return Account{std::move(value)};
    }
};

AccountLookupContext::AccountLookupContext(AllShardStates roots, std::shared_ptr<ParentAccountCache> parents,
    std::shared_ptr<const ParentAccountView> view, std::shared_ptr<vm::CellDbReader> reader)
    : impl_(std::make_unique<Impl>(std::move(roots))) {
  impl_->parents = std::move(parents);
  impl_->view = std::move(view);
  impl_->reader = std::move(reader);
}
AccountLookupContext::~AccountLookupContext() {
    g_statistics.record_count(LOOKUP_ACCOUNT_EVICTION, impl_->cache.stats().evictions);
}

bool AccountLookupContext::matches(const AllShardStates& roots) const {
    if (roots.size() != impl_->roots.size()) return false;
    for (size_t i = 0; i < roots.size(); ++i) {
        if (roots[i].get() == impl_->roots[i].get()) continue;
        if (roots[i].is_null() || impl_->roots[i].is_null() || roots[i]->get_hash() != impl_->roots[i]->get_hash()) {
            return false;
        }
    }
    return true;
}

td::Result<schema::AccountState> AccountLookupContext::lookup(const block::StdAddress& address) {
    std::promise<td::Result<schema::AccountState>> done;
    auto result = done.get_future();
    lookup_async(address, td::PromiseCreator::lambda([done = std::move(done)](td::Result<schema::AccountState> value) mutable {
        done.set_value(std::move(value));
    }));
    return result.get();
}

void AccountLookupContext::lookup_async(const block::StdAddress& address, td::Promise<schema::AccountState> promise) {
    {
        std::lock_guard lock(impl_->mutex);
        auto [it, first] = impl_->pending.try_emplace(address);
        if (!first) {
            it->second.push_back(std::move(promise));
            ++impl_->coalesced;
            g_statistics.record_count(LOOKUP_ACCOUNT_COALESCED);
            return;
        }
    }
    // Only the leader enters Cache::get. Do not hold the queue lock during
    // cell reads, or when invoking continuations (which may issue new lookups).
    memo::Access access;
    auto result = impl_->cache.get(address, [&] { return impl_->load(address); }, account_bytes, &access);
    if (result.is_error()) g_statistics.record_count(LOOKUP_ACCOUNT_ERROR);
    g_statistics.record_count(access == memo::Access::hit ? LOOKUP_ACCOUNT_HIT : LOOKUP_ACCOUNT_MISS);
    std::vector<td::Promise<schema::AccountState>> followers;
    {
        std::lock_guard lock(impl_->mutex);
        followers = std::move(impl_->pending.extract(address).mapped());
    }
    auto deliver = [&](td::Promise<schema::AccountState>& p) {
        if (result.is_error()) p.set_error(result.error().clone());
        else p.set_result(require_account(*result.ok()));
    };
    for (auto& follower : followers) deliver(follower);
    deliver(promise);
}

memo::Stats AccountLookupContext::stats() const {
    auto stats = impl_->cache.stats();
    std::lock_guard lock(impl_->mutex);
    stats.coalesced += impl_->coalesced;
    return stats;
}

td::Result<schema::AccountState> lookup_account(const AllShardStates& roots, const block::StdAddress& address,
                                               AccountLookupContext* context) {
    if (context && context->matches(roots)) return context->lookup(address);
    // Even an accidentally supplied context from another MC cannot leak its
    // account state into this lookup. Existing direct callers also use this path.
    g_statistics.record_count(LOOKUP_ACCOUNT_BYPASS);
    auto result = safe_parse::guard("Shard account lookup", [&]() -> td::Result<Account> {
        TRY_RESULT(shard, covering_shard(roots, address));
        return lookup_uncached(shard, address);
    });
    if (result.is_error()) {
        g_statistics.record_count(LOOKUP_ACCOUNT_ERROR);
        return result.move_as_error();
    }
    return require_account(result.move_as_ok());
}

td::Result<std::optional<schema::AccountState>> try_lookup_account(const AllShardStates& shard_states,
                                                                   const block::StdAddress& address) {
    return safe_parse::guard("Shard account lookup", [&]() -> td::Result<Account> {
        TRY_RESULT(shard, covering_shard(shard_states, address));
        return lookup_optional_impl(shard, address);
    });
}

void FetchAccountFromShardV2::start_up()
{
    promise_.set_result(lookup_account(shard_states_, address_));
    stop();
}
