#pragma once
#include <unordered_map>
#include "IndexData.h"
#include "td/utils/buffer.h"

td::Result<td::Bits256> ext_in_msg_get_normalized_hash(td::Ref<vm::Cell> ext_in_msg_cell);

enum class MessageBocs { Full, CellsOnly };

class ParseQuery: public td::actor::Actor {
public:
  // One cache per MC, shared by its shard blocks. Message rows own their
  // strings and trace IDs; the cache never points back into growing vectors.
  class MessageCache {
   public:
    explicit MessageCache(MessageBocs mode = MessageBocs::Full) : mode_(mode) {}
    std::size_t unpacked_messages() const { return unpacked_messages_; }
    std::size_t serialized_cells() const { return serialized_cells_; }

   private:
    friend class ParseQuery;
    const MessageBocs mode_;
    std::optional<int> version_;
    std::size_t unpacked_messages_{0};
    std::size_t serialized_cells_{0};
    std::unordered_map<td::Bits256, schema::Message> messages_;
    std::unordered_map<td::Bits256, td::BufferSlice> bocs_;
  };

private:
  const int mc_seqno_;
  schema::MasterchainBlockDataState mc_block_;
  std::shared_ptr<vm::CellDbReader> cell_db_reader_;
  ParsedBlockPtr result;
  td::Promise<ParsedBlockPtr> promise_;
  MessageCache messages_;
public:
  struct AccountStateShort {
    td::Bits256 account_cell_hash;
    uint64_t last_transaction_lt;
    td::Bits256 last_transaction_hash;
  };

  ParseQuery(int mc_seqno, schema::MasterchainBlockDataState mc_block, std::shared_ptr<vm::CellDbReader> cell_db_reader,
             td::Promise<ParsedBlockPtr> promise, MessageBocs bocs = MessageBocs::Full)
    : mc_seqno_(mc_seqno), mc_block_(std::move(mc_block)), cell_db_reader_(std::move(cell_db_reader)),
      result(std::make_shared<ParsedBlock>()), promise_(std::move(promise)), messages_(bocs) {}

  void start_up() override;

private:
  td::Status parse_impl();

  schema::Block parse_block(const td::Ref<vm::Cell>& root_cell, const ton::BlockIdExt& blk_id, block::gen::Block::Record& blk, const block::gen::BlockInfo::Record& info, 
                            const block::gen::BlockExtra::Record& extra, const td::optional<schema::Block> &mc_block);
  schema::MasterchainBlockShard parse_shard_state(const schema::Block& mc_block, const ton::BlockIdExt& shard_blk_id);
  static td::Result<schema::CurrencyCollection> parse_currency_collection(td::Ref<vm::CellSlice> csr);
  static td::Result<schema::Message> unpack_message(const td::Ref<vm::Cell>& cell, int global_version, MessageCache* cache);
  static td::Result<std::string> serialize_message_cell(const td::Ref<vm::Cell>& cell, MessageCache* cache);
  static td::Result<schema::TrStoragePhase> parse_tr_storage_phase(vm::CellSlice& cs);
  static td::Result<schema::TrCreditPhase> parse_tr_credit_phase(vm::CellSlice& cs);
  static td::Result<schema::TrComputePhase> parse_tr_compute_phase(vm::CellSlice& cs);
  static td::Result<schema::StorageUsed> parse_storage_used(vm::CellSlice& cs);
  static td::Result<schema::TrActionPhase> parse_tr_action_phase(vm::CellSlice& cs);
  static td::Result<schema::TrBouncePhase> parse_tr_bounce_phase(vm::CellSlice& cs);
  static td::Result<schema::SplitMergeInfo> parse_split_merge_info(td::Ref<vm::CellSlice>& cs);

  td::Result<std::vector<schema::Transaction>> parse_transactions(const ton::BlockIdExt& blk_id, const block::gen::Block::Record &block, 
                                const block::gen::BlockInfo::Record &info, const block::gen::BlockExtra::Record &extra,
                                std::map<td::Bits256, AccountStateShort> &account_states);
  static td::Result<schema::AccountState> parse_none_account(td::Ref<vm::Cell> account_root, block::StdAddress address, uint32_t gen_utime, td::Bits256 last_trans_hash, uint64_t last_trans_lt);

public: // Pure TLB-to-schema parsers reusable outside the actor pipeline.
  static td::Result<std::vector<schema::AccountState>> parse_account_states_new(ton::WorkchainId workchain_id, uint32_t gen_utime,
      const std::map<td::Bits256, AccountStateShort>& account_states, vm::CellDbReader& reader);
  static td::Status parse_block_fees(const block::gen::BlockExtra::Record& extra, schema::Block& result);
  static td::Status parse_block_value_flow(td::Ref<vm::Cell> value_flow, schema::Block& result);
  static td::Status parse_block_state_metrics(td::Ref<vm::Cell> state_root, schema::Block& result);
  // Standalone callers get full BoCs without retaining any cache.
  static td::Result<schema::Message> parse_message(td::Ref<vm::Cell> msg_cell, int global_version,
                                                   MessageCache* cache = nullptr);
  static td::Result<schema::TransactionDescr> process_transaction_descr(vm::CellSlice& td_cs);
  static td::Result<schema::Transaction> parse_transaction(td::Ref<vm::Cell> tx_root, ton::WorkchainId workchain,
                                                           int global_version, MessageCache* cache = nullptr);

public: //TODO: refactor
  static td::Result<schema::AccountState> parse_account(td::Ref<vm::Cell> account_root, uint32_t gen_utime, td::Bits256 last_trans_hash, uint64_t last_trans_lt);
};


class ParseManager: public td::actor::Actor {
  const MessageBocs bocs_;
public:
    explicit ParseManager(MessageBocs bocs = MessageBocs::Full) : bocs_(bocs) {}

    void parse(int mc_seqno, schema::MasterchainBlockDataState mc_block, std::shared_ptr<vm::CellDbReader> cell_db_reader, td::Promise<ParsedBlockPtr> promise) {
      td::actor::create_actor<ParseQuery>("parsequery", mc_seqno, std::move(mc_block), std::move(cell_db_reader),
                                         std::move(promise), bocs_).release();
    }
};
