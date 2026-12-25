#pragma once

#include "InsertManagerBase.h"
#include "clickhouse/block.h"

namespace clickhouse_storage {

inline constexpr const char* CREATE_NFT_TRANSFERS = R"SQL(
CREATE TABLE IF NOT EXISTS nft_transfers (
    transaction_hash FixedString(44),
    transaction_lt UInt64,
    transaction_now UInt32,
    transaction_aborted UInt8,
    query_id UInt64,
    nft_item String,
    nft_item_index String,
    nft_collection Nullable(String),
    old_owner Nullable(String),
    new_owner Nullable(String),
    response_destination String,
    custom_payload Nullable(String),
    forward_amount Nullable(String),
    forward_payload Nullable(String),
    trace_id FixedString(44),
    mc_seqno Int32
) ENGINE = ReplacingMergeTree(transaction_lt)
PRIMARY KEY (mc_seqno, transaction_lt, nft_item_index)
ORDER BY (mc_seqno, transaction_lt, nft_item_index, transaction_hash)
)SQL";

inline constexpr const char* CREATE_JETTON_MASTERS = R"SQL(
CREATE TABLE IF NOT EXISTS jetton_masters (
    address String,
    total_supply String,
    mintable UInt8,
    admin_address Nullable(String),
    jetton_content Map(String, String),
    jetton_wallet_code_hash FixedString(44),
    code_hash FixedString(44),
    data_hash FixedString(44),
    last_transaction_lt UInt64,
    last_transaction_now UInt32
) ENGINE = ReplacingMergeTree(last_transaction_lt)
PRIMARY KEY (address) ORDER BY (address)
)SQL";

QueueState batch_size(std::vector<InsertTaskStruct>& tasks);
clickhouse::Block blocks(const std::vector<InsertTaskStruct>& tasks);
clickhouse::Block transactions(const std::vector<InsertTaskStruct>& tasks, std::size_t rows);
clickhouse::Block messages(const std::vector<InsertTaskStruct>& tasks, std::size_t rows);
clickhouse::Block jetton_masters(const std::vector<InsertTaskStruct>& tasks);

template<class... Columns>
void reserve_columns(std::size_t rows, const Columns&... columns) {
    auto reserve = [rows](const auto& column) {
        if constexpr (requires { column->Reserve(rows); }) column->Reserve(rows);
    };
    (reserve(columns), ...);
}

}  // namespace clickhouse_storage
