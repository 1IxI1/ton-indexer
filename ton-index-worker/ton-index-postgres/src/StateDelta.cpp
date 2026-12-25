#include "StateDelta.h"

#include "AccountStateHistory.h"
#include "StateRows.h"
#include "parse_contract_methods.h"
#include "postgresql_tools.h"
#include "smc-interfaces/Tokens.h"
#include "td/utils/HashSet.h"

#include <algorithm>
#include <array>
#include <type_traits>
#include <unordered_map>

namespace state {
namespace {
using namespace td::actor;
using Address = block::StdAddress;
using Interface = schema::BlockchainInterfaceV2;
constexpr auto interface_count = std::variant_size_v<Interface>;

// The mask lives only in this connection's change set. Use the same variant
// indices when folding detections and when generating the per-table filters.
static_assert(interface_count < 31);
template <typename T, std::size_t I = 0>
constexpr std::uint32_t bit() {
  if constexpr (std::is_same_v<T, std::variant_alternative_t<I, Interface>>) {
    return 1u << I;
  } else {
    return bit<T, I + 1>();
  }
}
constexpr auto dns_entry_bit = 1u << interface_count;

struct Change {
  std::uint32_t seqno = 0;
  std::uint32_t first_change = 0;
  std::array<std::uint32_t, interface_count> first_seen{};
  const schema::AccountState* account;
  const std::vector<Interface>* interfaces;
  bool clear_dns = false;
  const schema::DnsWalletWrite* writer = nullptr;
  std::uint32_t writer_seqno = 0;
};

struct Code {
  td::Ref<vm::Cell> cell;
  std::vector<const block::ConfigInfo*> configs;
};

// Input owns all referenced cells and interface/event rows until every CPU job finishes.
struct Delta {
  Blocks input;
  std::vector<Change> changes;
  std::vector<Code> codes;
};

void fold(Delta& delta) {
  std::unordered_map<Address, Change> changes;
  std::unordered_map<td::Bits256, Code> codes;
  for (const auto& [seqno, parsed] : delta.input) {
    auto states = account_history::final_states(*parsed);
    std::unordered_map<Address, std::uint64_t> destroyed;
    for (const auto& shard : parsed->blocks_) {
      if (shard.workchain == -1 && shard.seqno != seqno) throw std::runtime_error("Incorrect state MC height");
      for (const auto& tx : shard.transactions) {
        const auto it = states.find(tx.account);
        // The historical parser can lack intermediate cells. Never move W
        // past a missing or stale final state.
        if (it == states.end() || it->second->last_trans_lt < tx.lt ||
            (it->second->last_trans_lt == tx.lt && it->second->hash != tx.account_state_hash_after)) {
          throw std::runtime_error("Missing final account state at MC " + std::to_string(seqno));
        }
        if (tx.end_status == schema::nonexist) {
          auto& lt = destroyed[tx.account];
          lt = std::max(lt, tx.lt);
        }
      }
    }
    for (const auto& [address, account] : states) {
      auto found = parsed->account_interfaces_.find(address);
      if (found == parsed->account_interfaces_.end()) {
        throw std::runtime_error("Missing interface detection at MC " + std::to_string(seqno));
      }
      auto& change = changes[address];
      if (!change.first_change) change.first_change = seqno;
      change.seqno = seqno;
      change.account = account;
      change.interfaces = &found->second;
      if (account->code_hash) {
        if (account->code.is_null()) throw std::runtime_error("Missing code cell");
        // Code and method dictionaries are append-only. Preserve even code
        // observed only between two updates to the same account.
        auto& code = codes.try_emplace(*account->code_hash, account->code).first->second;
        // A library may only become available later in the range.
        auto* config = parsed->mc_block_.config_.get();
        if (code.configs.empty() || code.configs.back() != config) code.configs.push_back(config);
      }
      bool dns = false;
      // Only a final active state can supply interfaces. Both an unknown
      // probe and a confirmed closure end the previous known token value;
      // the account itself remains visible unless it is nonexist.
      decltype(change.first_seen) seen{};
      if (account->account_status == "active" && !change.interfaces->empty()) {
        const auto probe = parsed->token_detection_.find(address);
        for (const auto& iface : *change.interfaces) {
          if (probe != parsed->token_detection_.end()) {
            if (std::holds_alternative<schema::JettonWalletDataV2>(iface) && probe->second.jetton_wallet != true) continue;
            if (std::holds_alternative<schema::NFTItemDataV2>(iface) && probe->second.nft_item != true) continue;
          }
          const auto prior = change.first_seen[iface.index()];
          seen[iface.index()] = prior ? prior : seqno;
          // An optional DNS getter can fail without changing the wallet writer.
          if (const auto* item = std::get_if<schema::NFTItemDataV2>(&iface)) {
            dns |= NftItemDetectorR::is_dns_collection(item->collection_address);
          }
        }
      }
      change.first_seen = seen;
      if (!dns || destroyed.contains(address)) {
        change.clear_dns = true;
        change.writer = nullptr;
      }
    }
    for (const auto& event : parsed->events_) {
      const auto* write = std::get_if<schema::DnsWalletWrite>(&event);
      if (!write) continue;
      const auto& address = write->nft_item_address;
      if (!states.contains(address)) throw std::runtime_error("DNS write without account state");
      auto& change = changes.at(address);
      auto reset = destroyed.find(address);
      if (change.account->account_status != "active" ||
          (reset != destroyed.end() && write->transaction_lt <= reset->second)) continue;
      if (!change.writer || change.writer->transaction_lt < write->transaction_lt) {
        change.writer = write;
        change.writer_seqno = seqno;
      }
    }
  }
  delta.changes.reserve(changes.size());
  for (auto& [_, change] : changes) delta.changes.push_back(change);
  delta.codes.reserve(codes.size());
  for (auto& [_, code] : codes) delta.codes.push_back(std::move(code));
}

using Cells = std::vector<td::Ref<vm::Cell>>;

Task<td::Unit> load_cells(std::shared_ptr<const Cells> cells, std::size_t part, std::size_t parts) {
  constexpr std::size_t reads_per_turn = 64;
  std::size_t reads = 0;
  for (std::size_t i = part; i < cells->size(); i += parts) {
    co_await (*cells)[i]->load_cell();
    if (++reads == reads_per_turn) {
      co_await yield_on_current();
      reads = 0;
    }
  }
  co_return td::Unit{};
}

Task<td::Unit> prefetch_data(const Delta& delta, const WriterOptions& options) {
  constexpr unsigned min_depth = 10;
  constexpr std::size_t min_parallel_reads = 16;
  if (options.parallelism < 2) co_return td::Unit{};

  Cells level;
  for (const auto& change : delta.changes) {
    const auto& a = *change.account;
    if (a.account_status != "nonexist" && store_account_data(a, options.max_data_depth) &&
        a.data->get_depth() >= min_depth) {
      level.push_back(a.data);
    }
  }

  // Warm the original lazy cells. The BOC serializer still walks the original references.
  td::HashSet<vm::CellHash> seen;
  Cells next, missing;
  while (!level.empty()) {
    missing.clear();
    for (const auto& cell : level) {
      if (!cell->is_loaded()) missing.push_back(cell);
    }
    if (missing.size() >= min_parallel_reads) {
      auto cells = std::make_shared<const Cells>(std::move(missing));
      const auto parts = std::min(options.parallelism, cells->size());
      std::vector<StartedTask<td::Unit>> jobs;
      for (std::size_t i = 0; i < parts; ++i) {
        jobs.push_back(spawn_actor("PrefetchCells", load_cells(cells, i, parts)));
      }
      for (auto& job : jobs) co_await std::move(job);
    }
    next.clear();
    for (const auto& cell : level) {
      auto loaded = co_await cell->load_cell();
      for (unsigned i = 0; i < loaded.data_cell->size_refs(); ++i) {
        auto child = loaded.data_cell->get_ref(i);
        if (seen.insert(child->get_hash()).second) next.push_back(std::move(child));
      }
    }
    level.swap(next);
  }
  co_return td::Unit{};
}

Task<AccountRows> prepare_part(std::shared_ptr<const Delta> delta, std::size_t part, std::size_t parts, int depth) {
  AccountRows rows;
  try {
    for (std::size_t i = part; i < delta->changes.size(); i += parts) {
      const auto& change = delta->changes[i];
      if (change.account->account_status != "nonexist") rows.add(*change.account, change.seqno, depth);
    }
    for (std::size_t i = part; i < delta->codes.size(); i += parts) {
      const auto& code = delta->codes[i];
      ContractCode row{td::Bits256(code.cell->get_hash().bits()), code.cell, {}};
      for (const auto* config : code.configs) {
        auto methods = parse_contract_methods(code.cell, config);
        if (methods.is_ok()) {
          row.methods = methods.move_as_ok();
          break;
        }
      }
      rows.add(row);
    }
  } catch (const std::exception& e) {
    co_return td::Status::Error("Preparing account state: " + std::string(e.what()));
  }
  co_return rows;
}

struct VersionedTable {
  const char* name;
  std::uint32_t mask;
  bool paged = false;
  const char* key = "address";
  const char* target = nullptr;
};

constexpr VersionedTable versioned_tables[] = {
    {"jetton_masters", bit<schema::JettonMasterDataV2>(), true},
    {"jetton_wallets", bit<schema::JettonWalletDataV2>(), true},
    {"nft_collections", bit<schema::NFTCollectionDataV2>(), true},
    {"nft_items", bit<schema::NFTItemDataV2>(), true},
    {"getgems_nft_sales", bit<schema::GetGemsNftFixPriceSaleData>() | bit<schema::GetGemsNftFixPriceSaleV4Data>(),
     false, "address", "nft_address"},
    {"getgems_nft_auctions", bit<schema::GetGemsNftAuctionData>(), false, "address", "nft_addr"},
    {"multisig", bit<schema::MultisigContractData>(), true},
    {"multisig_orders", bit<schema::MultisigOrderData>(), true},
    {"vesting_contracts", bit<schema::VestingData>(), true},
    {"telemint_nft_items", bit<schema::TelemintData>()},
    {"dex_pools", bit<schema::DedustPoolData>()},
    {"nominator_pools", bit<schema::NominatorPoolData>()},
    {"dns_entries", dns_entry_bit, false, "nft_item_address"}};

std::string prune_sql() {
  // All final interface rows are staged. Preserve an existing pagination ID
  // only if the interface survived every observation of this address.
  std::string sql = R"SQL(
    WITH prune_accounts AS (
      DELETE FROM latest_account_states t USING pg_temp.state_changes c
      WHERE c.removed AND t.account=c.address AND t.source_mc_seqno<c.seqno AND t.last_trans_lt<=c.lt
    ), prune_writers AS (
      DELETE FROM dns_wallet_writers d USING pg_temp.state_changes c
      WHERE c.clear_dns AND d.nft_item_address=c.address AND d.source_mc_seqno<c.seqno AND d.write_lt<=c.lt
    ), prune_whitelist AS (
      DELETE FROM vesting_whitelist w USING pg_temp.state_changes c
      WHERE w.vesting_contract_address=c.address AND w.source_mc_seqno<c.seqno
        AND NOT EXISTS (SELECT FROM vesting_contracts v WHERE v.address=c.address
                        AND (v.source_mc_seqno>c.seqno OR v.last_transaction_lt>c.lt))
    )
  )SQL";
  for (const auto& table : versioned_tables) {
    sql += std::string(", prune_") + table.name + " AS (DELETE FROM " + table.name +
           " t USING pg_temp.state_changes c WHERE (c.kept & " + std::to_string(table.mask) + ")=0"
           " AND t." + table.key + "=c.address AND t.source_mc_seqno<c.seqno"
           " AND (t.last_transaction_lt IS NULL OR t.last_transaction_lt<=c.lt)";
    if (table.target) sql += std::string(" RETURNING t.") + table.target;
    sql += ")";
  }
  // Save old targets of disappearing and redirected markets in the same
  // statement. New targets are already available in the staging tables.
  return sql + R"SQL(
    INSERT INTO pg_temp.affected_items
      SELECT nft_address FROM prune_getgems_nft_sales
      UNION ALL SELECT nft_addr FROM prune_getgems_nft_auctions
      UNION ALL SELECT s.nft_address FROM getgems_nft_sales s JOIN pg_temp.stage_getgems_nft_sales n USING (address)
        WHERE s.nft_address IS DISTINCT FROM n.nft_address
      UNION ALL SELECT a.nft_addr FROM getgems_nft_auctions a JOIN pg_temp.stage_getgems_nft_auctions n USING (address)
        WHERE a.nft_addr IS DISTINCT FROM n.nft_addr
  )SQL";
}

void prepare_changes(PreparedCopyBatch& batch, const Delta& delta) {
  CopyTextRows changed;
  std::vector<InterfaceRow> interfaces;
  PopulateTableStream writers(batch, "dns_wallet_writers",
      {"nft_item_address", "writer", "write_lt", "write_tx_hash", "write_op", "source_mc_seqno"}, 1000);
  writers.setConflictDoUpdate({"nft_item_address"}, "dns_wallet_writers.source_mc_seqno <= EXCLUDED.source_mc_seqno "
                                                   "AND dns_wallet_writers.write_lt <= EXCLUDED.write_lt");
  for (const auto& change : delta.changes) {
    const auto& address = change.account->account;
    std::uint32_t kept = 0;
    for (const auto& iface : *change.interfaces) {
      const auto first = change.first_seen[iface.index()];
      if (!first) continue;
      if (first == change.first_change) kept |= 1u << iface.index();
      if (const auto* item = std::get_if<schema::NFTItemDataV2>(&iface); item && item->dns_entry) {
        kept |= dns_entry_bit;
      }
      std::visit([&](const auto& value) {
        if (value.address != address) throw std::runtime_error("Mismatched state interface address");
        if (value.last_transaction_lt != change.account->last_trans_lt) {
          throw std::runtime_error("Mismatched state interface LT");
        }
        interfaces.push_back({change.seqno, value, first});
      }, iface);
    }
    // StateRows only emits Telemint alongside a detected NFT.
    if (!(kept & bit<schema::NFTItemDataV2>())) kept &= ~bit<schema::TelemintData>();
    changed.write(std::make_tuple(address, change.seqno, kept, change.account->last_trans_lt,
                                  change.clear_dns, change.account->account_status == "nonexist"));
    if (const auto* w = change.writer) {
      const std::string op = w->op == 0x1a0b9d51 ? "edit_content" : "change_dns_record";
      writers.insert_row(std::make_tuple(address, w->writer, w->transaction_lt, w->transaction_hash, op, change.writer_seqno));
    }
  }

  batch.append("pg_temp.state_changes", "address,seqno,kept,lt,clear_dns,removed", "", changed.take());

  // Live COPYs only populate private, pre-created session tables. Load
  // them all before pruning, retaining the relative order of the upserts.
  const auto start = batch.commands.size();
  if (!interfaces.empty()) append_interfaces(batch, interfaces, true);
  const auto upserts = std::stable_partition(batch.commands.begin() + start, batch.commands.end(),
                                             [](const auto& cmd) { return cmd.chunks != nullptr; });
  static const auto prune = prune_sql();
  batch.commands.insert(upserts, PreparedCopyBatch::Command{prune, {}});
  writers.finish();

  // source_mc_seqno versions the NFT contract. Recomputing a derived owner
  // must not turn a market change into a new version of that contract.
  batch.commands.push_back({R"SQL(
    WITH touched AS (
      SELECT address FROM pg_temp.affected_items
      UNION SELECT address FROM pg_temp.stage_nft_items
      UNION SELECT nft_address FROM pg_temp.stage_getgems_nft_sales
      UNION SELECT nft_addr FROM pg_temp.stage_getgems_nft_auctions
    ), owners AS (
      SELECT n.address, COALESCE(s.nft_owner_address, a.nft_owner, n.owner_address) AS owner
      FROM touched t JOIN nft_items n USING (address)
      LEFT JOIN getgems_nft_sales s ON s.address=n.owner_address AND s.nft_address=n.address
      LEFT JOIN getgems_nft_auctions a ON a.address=n.owner_address AND a.nft_addr=n.address
    )
    UPDATE nft_items n SET real_owner=o.owner FROM owners o
    WHERE n.address=o.address AND n.real_owner IS DISTINCT FROM o.owner
  )SQL", {}});
}
}  // namespace

std::string init_session_sql() {
  std::string sql = R"SQL(DO $init$ BEGIN
    CREATE TEMP TABLE state_changes (address tonaddr PRIMARY KEY, seqno int, kept int, lt bigint,
                                     clear_dns bool, removed bool) ON COMMIT DELETE ROWS;
    CREATE TEMP TABLE affected_items (address tonaddr) ON COMMIT DELETE ROWS;
  )SQL";
  auto stage = [&](const std::string& table, bool paged = false) {
    sql += "CREATE TEMP TABLE stage_" + table + " ON COMMIT DELETE ROWS AS SELECT *";
    if (paged) sql += ", NULL::int AS first_seen";
    sql += " FROM " + table + " WITH NO DATA;\n";
  };
  for (const auto& table : versioned_tables) stage(table.name, table.paged);
  for (const auto* table : {"account_codes", "contract_methods", "latest_account_states", "dns_wallet_writers",
                            "vesting_whitelist"}) stage(table);
  return sql + "END $init$";
}

Task<PreparedCopyBatch> prepare_delta(Blocks blocks, WriterOptions options) {
  auto delta = std::make_shared<Delta>();
  delta->input = std::move(blocks);
  PreparedCopyBatch batch{.session_staging = true};
  try {
    fold(*delta);
    if (delta->changes.empty()) co_return batch;
    co_await prefetch_data(*delta, options);
    const auto parts = std::min(options.parallelism, 1 + (delta->changes.size() - 1) / options.chunk_size);
    std::vector<StartedTask<AccountRows>> jobs;
    for (std::size_t i = 0; i < parts; ++i) {
      jobs.push_back(spawn_actor("PrepareStateAccounts", prepare_part(delta, i, parts, options.max_data_depth)));
    }
    PreparedCopyBatch links{.session_staging = true};
    prepare_changes(links, *delta);
    std::vector<AccountRows> accounts;
    for (auto& job : jobs) accounts.push_back(co_await std::move(job));
    append_accounts(batch, std::move(accounts));
    for (auto& cmd : links.commands) batch.commands.push_back(std::move(cmd));
  } catch (const std::exception& e) {
    co_return td::Status::Error("Preparing state delta: " + std::string(e.what()));
  }
  co_return batch;
}

}  // namespace state
