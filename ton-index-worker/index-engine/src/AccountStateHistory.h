#pragma once

#include "IndexData.h"

namespace account_history {

using FinalStates = std::unordered_map<block::StdAddress, const schema::AccountState*>;
// Shared with interface detection: select the last state before filtering code/data.
FinalStates final_states(const ParsedBlock& block);

struct TokenStates {
    std::vector<schema::JettonWalletState> jetton_wallets;
    std::vector<schema::NFTItemState> nft_items;
};

// Borrows the block's transactions and states. Validate before TraceAssembler
// consumes the MC and keep the index only until both histories are complete.
// A skipped MC returns a null index without visiting transactions or states.
struct AccountIndex;
using AccountIndexPtr = std::shared_ptr<const AccountIndex>;
td::Result<AccountIndexPtr> build_index(std::uint32_t mc_seqno, const ParsedBlock& block, bool enabled);

void collect_states_async(ParsedBlockPtr block, AccountIndexPtr index, std::shared_ptr<vm::CellDbReader> reader,
                          td::Promise<ParsedBlockPtr> promise);

// Both histories share one transaction walk, boundary-state read and method cache.
td::Result<TokenStates> collect_states(std::uint32_t mc_seqno, const ParsedBlock& block);

}  // namespace account_history
