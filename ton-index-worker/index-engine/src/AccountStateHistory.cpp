#include "AccountStateHistory.h"

#include "convert-utils.h"
#include "parse_contract_methods.h"
#include "safe-parse.h"
#include "vm/db/DynamicBagOfCellsDb.h"

namespace account_history {

struct AccountInterval {
    const schema::Transaction* first = nullptr;
    const schema::Transaction* last = nullptr;
    const schema::AccountState* state = nullptr;
    bool may_change_code = false;
};

struct AccountIndex {
    std::uint32_t mc_seqno;
    std::uint32_t gen_utime;
    std::vector<AccountInterval> accounts;
};

namespace {

void select_latest(const schema::AccountState*& last, const schema::AccountState& state) {
    if (!last || last->last_trans_lt < state.last_trans_lt) {
        last = &state;
    }
}

bool may_change_code(const schema::Transaction& tx) {
    // Include destruction and reactivation inside one MC. SETCODE contributes
    // to spec_actions, but a special action alone does not prove a code change.
    if (tx.orig_status != schema::active || tx.end_status != schema::active) {
        return true;
    }
    return std::visit([](const auto& descr) {
        if constexpr (requires { descr.action; }) {
            return !descr.aborted && descr.action && descr.action->success && descr.action->spec_actions != 0;
        }
        return false;
    }, tx.description);
}

// Read only Account/AccountStorage/StateInit headers and the code reference;
// neither account data nor the account's currency dictionaries are traversed.
td::Result<td::Ref<vm::Cell>> previous_active_code(const td::Ref<vm::DataCell>& root,
                                                  const schema::Transaction& first) {
    if (root.is_null() || td::Bits256(root->get_hash().bits()) != first.account_state_hash_before) {
        return td::Status::Error(PSLICE() << "Missing or mismatched token history pre-state for " << first.account);
    }
    block::gen::Account::Record_account account;
    block::gen::AccountStorage::Record storage;
    block::gen::AccountState::Record_account_active active;
    block::gen::StateInit::Record init;
    if (!(tlb::unpack_cell(root, account) && tlb::csr_unpack(account.storage, storage) &&
          tlb::csr_unpack(storage.state, active) && tlb::csr_unpack(active.x, init))) {
        return td::Status::Error("Invalid active account in token history pre-state");
    }
    TRY_RESULT(address, convert::to_std_address(account.addr));
    if (!(address == first.account)) {
        return td::Status::Error("Token history pre-state address mismatch");
    }
    auto& code = init.code.write();
    return code.fetch_long(1) ? code.fetch_ref() : td::Ref<vm::Cell>{};
}

void assign_payload(schema::JettonWalletState& row, const schema::JettonWalletDataV2& data) {
    row.balance = data.balance;
    if (!row.valid()) {
        row.existing.reset();
        row.balance.clear();
    }
}

void assign_payload(schema::NFTItemState& row, const schema::NFTItemDataV2& data) {
    row.existing = data.init;
    if (data.init) {
        row.owner = data.owner_address;
    }
}

template<class Interface, class Row>
void append_observation(std::vector<Row>& rows, Row row, const ParsedBlock& parsed,
                        const schema::AccountState* state, bool eligible) {
    bool verified = false;
    if (state && row.existing == true) {
        auto found = parsed.account_interfaces_.find(row.account);
        if (found != parsed.account_interfaces_.end()) {
            for (const auto& interface : found->second) {
                const auto* data = std::get_if<Interface>(&interface);
                if (data && data->address == row.account && data->last_transaction_lt == row.last_tx_lt &&
                    state->code_hash == data->code_hash && state->data_hash == data->data_hash) {
                    assign_payload(row, *data);
                    verified = row.existing.has_value();
                    break;
                }
            }
        }
        if (!verified) {
            row.existing.reset();
        }
    }
    // A successful probe supports nonstandard dispatchers too. A getter on
    // either boundary admits false/unknown rows without overriding the probe.
    if (verified || eligible) {
        rows.push_back(std::move(row));
    }
}

}  // namespace

FinalStates final_states(const ParsedBlock& parsed) {
    FinalStates states;
    states.reserve(parsed.account_states_.size());
    for (const auto& state : parsed.account_states_) {
        select_latest(states[state.account], state);
    }
    return states;
}

td::Result<AccountIndexPtr> build_index(std::uint32_t mc_seqno, const ParsedBlock& parsed, bool enabled) {
    if (!enabled) {
        return AccountIndexPtr{};
    }
    const schema::Block* mc = nullptr;
    std::unordered_map<block::StdAddress, AccountInterval> intervals;
    intervals.reserve(parsed.account_states_.size());
    for (const auto& block : parsed.blocks_) {
        if (block.workchain == -1) {
            if (mc || block.seqno != mc_seqno || mc_seqno == 0) {
                return td::Status::Error("Token history requires one matching masterchain block");
            }
            mc = &block;
        }
        if (block.mc_block_workchain != -1 || block.mc_block_seqno != mc_seqno) {
            return td::Status::Error("Token history contains a block from another MC");
        }
        for (const auto& tx : block.transactions) {
            if (tx.mc_seqno != mc_seqno || tx.account.workchain != block.workchain) {
                return td::Status::Error("Token history contains a transaction from another block");
            }
            auto& interval = intervals[tx.account];
            if (!interval.first || tx.lt < interval.first->lt) {
                interval.first = &tx;
            }
            if (!interval.last || interval.last->lt < tx.lt) {
                interval.last = &tx;
            }
            interval.may_change_code = interval.may_change_code || may_change_code(tx);
        }
    }
    if (!mc) {
        return td::Status::Error("Token history is missing its masterchain block");
    }
    for (const auto& state : parsed.account_states_) {
        if (auto it = intervals.find(state.account); it != intervals.end()) {
            select_latest(it->second.state, state);
        }
    }

    // Keep only the endpoints across trace assembly and detector retries.
    auto index = std::make_shared<AccountIndex>();
    index->mc_seqno = mc_seqno;
    index->gen_utime = mc->gen_utime;
    index->accounts.reserve(intervals.size());
    for (auto& [address, interval] : intervals) {
        const auto* tx = interval.last;
        switch (tx->end_status) {
        case schema::AccountStatus::nonexist:
        case schema::AccountStatus::uninit:
        case schema::AccountStatus::frozen:
            if (interval.first->orig_status != schema::AccountStatus::active) {
                continue;
            }
            interval.state = nullptr;
            break;
        case schema::AccountStatus::active:
            if (!interval.state || interval.state->last_trans_lt != tx->lt ||
                interval.state->hash != tx->account_state_hash_after) {
                return td::Status::Error(PSLICE() << "Missing final active state for " << address << " lt=" << tx->lt);
            }
            break;
        default:
            return td::Status::Error("Invalid final account status in token history");
        }
        index->accounts.push_back(interval);
    }
    return AccountIndexPtr(std::move(index));
}

namespace {

struct TokenGetters {
    bool jetton_wallet;
    bool nft_item;
};

td::Result<TokenStates> collect_indexed(const AccountIndex& index, const ParsedBlock& parsed,
                                        vm::CellDbReader* reader) {
    // Remember unknown metadata only within this MC/config. The shared cache
    // owns the method lists; each distinct code needs just two lookups here.
    std::unordered_map<td::Bits256, std::optional<TokenGetters>> candidates;
    auto getters = [&](const td::Ref<vm::Cell>& code) -> std::optional<TokenGetters> {
        if (code.is_null()) {
            return TokenGetters{};
        }
        const td::Bits256 hash = code->get_hash().bits();
        auto [found, inserted] = candidates.try_emplace(hash);
        if (inserted) {
            auto info = get_contract_method_info(code, parsed.mc_block_.config_.get());
            if (info.is_ok()) {
                found->second = TokenGetters{info.ok()->has(JettonWalletDetectorR::DATA_METHOD_ID),
                                             info.ok()->has(NftItemDetectorR::DATA_METHOD_ID)};
            } else {
                LOG(DEBUG) << "Cannot establish token history eligibility for code " << hash.to_hex()
                           << ": " << info.move_as_error();
            }
        }
        return found->second;
    };

    TokenStates result;
    auto observe = [&](const AccountInterval& interval, std::optional<TokenGetters> before) {
        const auto* tx = interval.last;
        const auto& address = tx->account;
        const auto* state = interval.state;
        TokenDetectionStatus detection;
        std::optional<TokenGetters> after;
        if (state) {
            after = getters(state->code);
            if (auto probe = parsed.token_detection_.find(address); probe != parsed.token_detection_.end()) {
                detection = probe->second;
            }
        } else {
            detection.jetton_wallet = detection.nft_item = false;
        }
        append_observation<schema::JettonWalletDataV2>(result.jetton_wallets,
            schema::JettonWalletState{address, index.mc_seqno, index.gen_utime, tx->lt, detection.jetton_wallet, {}},
            parsed, state, (before && before->jetton_wallet) || (after && after->jetton_wallet));
        append_observation<schema::NFTItemDataV2>(result.nft_items,
            schema::NFTItemState{address, index.mc_seqno, index.gen_utime, tx->lt, detection.nft_item, {}},
            parsed, state, (before && before->nft_item) || (after && after->nft_item));
    };

    constexpr std::size_t batch_size = 128;
    std::vector<const AccountInterval*> batch;
    auto flush = [&]() -> td::Status {
        if (batch.empty()) return td::Status::OK();
        if (!reader) return td::Status::Error("Missing CellDB reader for token history pre-state");
        std::vector<td::Slice> hashes;
        hashes.reserve(batch.size());
        for (const auto* interval : batch) {
            // The first transaction's before-hash is the previous MC boundary.
            hashes.push_back(interval->first->account_state_hash_before.as_slice());
        }
        std::vector<td::Ref<vm::DataCell>> roots;
        if (hashes.size() == 1) {
            TRY_RESULT(root, reader->load_cell(hashes.front()));
            roots.push_back(std::move(root));
        } else {
            TRY_RESULT_ASSIGN(roots, reader->load_bulk(hashes));
            if (roots.size() != batch.size()) {
                return td::Status::Error("Wrong number of token history pre-states");
            }
        }
        for (std::size_t i = 0; i < batch.size(); ++i) {
            TRY_RESULT(code, previous_active_code(roots[i], *batch[i]->first));
            observe(*batch[i], getters(code));
        }
        batch.clear();
        return td::Status::OK();
    };
    for (const auto& interval : index.accounts) {
        if (interval.first->orig_status == schema::active && interval.may_change_code) {
            batch.push_back(&interval);
            if (batch.size() == batch_size) {
                TRY_STATUS(flush());
            }
        } else {
            observe(interval, std::nullopt);
        }
    }
    TRY_STATUS(flush());
    return result;
}

class Collector final : public td::actor::Actor {
public:
    Collector(ParsedBlockPtr block, AccountIndexPtr index, std::shared_ptr<vm::CellDbReader> reader,
              td::Promise<ParsedBlockPtr> promise)
        : block_(std::move(block)), index_(std::move(index)), reader_(std::move(reader)), promise_(std::move(promise)) {}

    void start_up() override {
        auto history = safe_parse::guard("Token history", [&] { return collect_indexed(*index_, *block_, reader_.get()); });
        if (history.is_error()) {
            promise_.set_error(history.move_as_error());
        } else {
            auto states = history.move_as_ok();
            block_->jetton_wallet_states_ = std::move(states.jetton_wallets);
            block_->nft_item_states_ = std::move(states.nft_items);
            promise_.set_value(std::move(block_));
        }
        stop();
    }

private:
    ParsedBlockPtr block_;
    AccountIndexPtr index_;
    std::shared_ptr<vm::CellDbReader> reader_;
    td::Promise<ParsedBlockPtr> promise_;
};

}  // namespace

void collect_states_async(ParsedBlockPtr block, AccountIndexPtr index, std::shared_ptr<vm::CellDbReader> reader,
                          td::Promise<ParsedBlockPtr> promise) {
    td::actor::create_actor<Collector>("TokenHistory", std::move(block), std::move(index), std::move(reader),
                                      std::move(promise)).release();
}

td::Result<TokenStates> collect_states(std::uint32_t mc_seqno, const ParsedBlock& block) {
    TRY_RESULT(index, build_index(mc_seqno, block, true));
    return safe_parse::guard("Token history", [&] { return collect_indexed(*index, block, block.cell_db_reader_.get()); });
}

}  // namespace account_history
