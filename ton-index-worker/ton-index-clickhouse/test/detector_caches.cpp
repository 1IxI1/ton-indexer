#include <cstddef>
#include <initializer_list>
#include <memory>
#include <string>
#include <utility>
#include <variant>
#include <vector>

#include "AccountStateHistory.h"
#include "ActionDetector.h"
#include "BlockInterfacesDetector.h"
#include "Statistics.h"
#include "smc-interfaces/AccountLookupContext.h"
#include "../../tondb-scanner/test/smc-fixture.h"
#include "../../tondb-scanner/test/cell-reader.h"
#include "td/actor/TestScheduler.h"
#include "vm/cp0.h"

namespace {

struct Detection {
    std::vector<FullDetector::DetectedInterface> interfaces;
    TokenDetectionStatus status;
    std::string stats;
};

Detection detect(td::Ref<vm::Cell> code, bool filter, AllShardStates roots = {}) {
    Detection result;
    g_statistics.generate_report_and_reset();
    auto status = std::make_shared<TokenDetectionStatus>();
    bool finished = false;
    td::actor::TestScheduler scheduler;
    scheduler.run([&]() -> td::actor::Task<> {
        td::actor::create_actor<FullDetector>("filter_test", block::StdAddress(0, td::Bits256::zero()),
            code, vm::CellBuilder().finalize(), roots, test_smc_config(1700000000),
            td::PromiseCreator::lambda([&](td::Result<std::vector<FullDetector::DetectedInterface>> value) {
                result.interfaces = value.move_as_ok();
                result.status = *status;
                finished = true;
            }), status, DetectionOptions{filter, nullptr}).release();
        while (!finished) co_await scheduler.wait_sync_work();
        co_return td::Unit{};
    });
    result.stats = g_statistics.generate_report_and_reset();
    return result;
}

void count_is(const std::string& report, const std::string& name, std::size_t count) {
    CHECK(report.find(name + " COUNT : " + std::to_string(count) + "\n") != std::string::npos);
}

void same(const Detection& a, const Detection& b) {
    CHECK(a.status.jetton_wallet == b.status.jetton_wallet && a.status.nft_item == b.status.nft_item);
    CHECK(a.interfaces.size() == b.interfaces.size());
    // These fixtures either detect nothing or one NFT, including the custom
    // selector whose get_nft_data is not in its dictionary.
    if (!a.interfaces.empty()) {
        const auto& x = std::get<NftItemDetectorR::Result>(a.interfaces.at(0));
        const auto& y = std::get<NftItemDetectorR::Result>(b.interfaces.at(0));
        CHECK(x.address == y.address && x.init == y.init && td::cmp(x.index, y.index) == 0);
        CHECK(x.collection_address == y.collection_address && x.owner_address == y.owner_address && x.content == y.content);
    }
}

void check_filter() {
    constexpr auto detector_count = std::variant_size_v<FullDetector::DetectedInterface>;
    auto throw11 = vm::CellBuilder().store_long(0xf20b, 16).finalize();
    for (auto [method, expected_skips] : {std::pair{42U, 10U}, {97026U, 9U}, {72748U, 8U}, {123140U, 9U}}) {
        auto code = test_method_dispatcher(method, throw11);
        auto baseline = detect(code, false);
        auto filtered = detect(code, true);
        same(baseline, filtered);
        count_is(baseline.stats, "indexer.detector.started", detector_count);
        count_is(filtered.stats, "indexer.detector.started", detector_count - expected_skips);
        count_is(filtered.stats, "indexer.detector.skipped", expected_skips);
        // A declared getter throwing 11 is unknown, not an absent interface.
        if (method == 97026) CHECK(!filtered.status.jetton_wallet.has_value());
    }
    auto nft = test_nft_code(false, {}, {});
    auto baseline = detect(nft, false);
    auto filtered = detect(nft, true);
    same(baseline, filtered);
    CHECK(filtered.interfaces.size() == 1 && filtered.status.nft_item == true);
    count_is(filtered.stats, "indexer.detector.skipped", 9);

    // A successfully parsed dictionary followed by a custom missing-key path:
    // it implements get_nft_data OUTSIDE the dictionary. Filtering would lose it.
    vm::CellSlice header(vm::NoVm{}, nft);
    header.advance(40);
    vm::Dictionary nft_methods(header.fetch_ref(), 19);
    auto nft_body = nft_methods.lookup(td::BitArray<19>(102351));
    vm::Dictionary dictionary(19);
    CHECK(dictionary.set(td::BitArray<19>(42), vm::load_cell_slice_ref(throw11)));
    auto custom = vm::CellBuilder().store_long(0xff00f4a413LL, 40).store_ref(dictionary.get_root_cell())
        .store_long(0xf4bc30, 24).append_cellslice(nft_body).finalize();
    CHECK(parse_contract_methods(custom).is_ok());
    CHECK(!get_contract_method_info(custom).move_as_ok()->exhaustive);
    baseline = detect(custom, false);
    filtered = detect(custom, true);
    same(baseline, filtered);
    CHECK(filtered.interfaces.size() == 1 && filtered.status.nft_item == true);
    count_is(filtered.stats, "indexer.detector.started", detector_count);
    count_is(filtered.stats, "indexer.detector.filter_fallback", 1);

    const block::StdAddress wallet(0, td::Bits256::zero()), master(0, td::Bits256::ones());
    auto master_code = test_method_dispatcher(103289, vm::CellBuilder().store_long(0, 8).finalize());
    auto custom_wallet = vm::CellBuilder().store_long(0xff00f4a413LL, 40).store_ref(dictionary.get_root_cell())
        .store_long(0xf4bc30, 24).store_ref(test_wallet_body(wallet, master)).finalize();
    auto detected = detect(custom_wallet, true, {test_shard_with_account(master, master_code)});
    CHECK(detected.status.jetton_wallet == true && detected.interfaces.size() == 1);
    CHECK(std::get<JettonWalletDetectorR::Result>(detected.interfaces.front()).owner == wallet);
    auto custom_throw = vm::CellBuilder().store_long(0xff00f4a413LL, 40).store_ref(dictionary.get_root_cell())
        .store_long(0xf4bc30, 24).store_ref(throw11).finalize();
    CHECK(!detect(custom_throw, true).status.jetton_wallet.has_value());

    same(detect(throw11, false), detect(throw11, true));
    count_is(detect(throw11, true).stats, "indexer.detector.started", detector_count);
}

void check_metadata() {
    const block::StdAddress owner(0, td::Bits256::ones());
    auto wallet = vm::CellBuilder().store_long(42, 8).finalize();
    auto empty = vm::CellBuilder().finalize();
    auto uri = vm::CellBuilder().store_long(1, 8).store_long('x', 8).finalize();
    auto dictionary = vm::CellBuilder().store_zeroes(9).finalize();  // onchain#00 + hme_empty$0
    int amount = 0;
    for (auto content : {empty, uri, dictionary}) {
        ++amount;
        auto master_body = vm::CellBuilder().store_long(0x70 + amount, 8).store_long(0x7f, 8)
            .store_long(0x89, 8).store_ref(test_address_cell(owner))
            .store_long(0x88, 8).store_ref(content).store_long(0x88, 8).store_ref(wallet).finalize();
        auto collection_body = vm::CellBuilder().store_long(0x70 + amount, 8)
            .store_long(0x88, 8).store_ref(content).store_long(0x89, 8).store_ref(test_address_cell(owner)).finalize();
        auto master = detect(test_method_dispatcher(106029, master_body), true);
        auto collection = detect(test_method_dispatcher(102491, collection_body), true);
        const auto& m = std::get<JettonMasterDetectorR::Result>(master.interfaces.at(0));
        const auto& c = std::get<NftCollectionDetectorR::Result>(collection.interfaces.at(0));
        CHECK(m.total_supply->to_long() == amount && m.admin_address == owner && m.mintable);
        CHECK(m.jetton_wallet_code_hash == wallet->get_hash());
        CHECK(c.next_item_index->to_long() == amount && c.owner_address == owner);
        CHECK(m.jetton_content == c.collection_content);
        if (amount == 1) CHECK(!m.jetton_content);
        if (amount == 2) CHECK(m.jetton_content && m.jetton_content->at("uri") == "x");
        if (amount == 3) CHECK(m.jetton_content && m.jetton_content->empty());
    }
}

void check_getgems() {
    const block::StdAddress address(0, td::Bits256::ones());
    auto body = [&](bool auction, bool v4, bool invalid = false) {
        vm::CellBuilder b;
        if (v4) b.store_long(0x71, 8);  // activated
        else b.store_long(0x82, 8).store_long(2, 5).store_long(auction ? 0x415543 : 0x46495850, 35);
        b.store_long(0x7071, 16);  // not complete, timestamp 1
        auto push_address = [&] { b.store_long(0x89, 8).store_ref(test_address_cell(address)); };
        push_address();
        push_address();
        b.store_long(0x8b0275, 24).store_long(0x8b0271, 24);  // addr_none, 5, addr_none, 1
        push_address();
        b.store_long(0x72, 8);
        if (auction) {
            b.store_long(0x73, 8);
            if (invalid) b.store_long(0x70, 8);  // field 12 must be a slice
            else push_address();
            for (int i = 13; i < 20; ++i) b.store_long(0x70, 8);
        }
        if (v4) b.store_long(0x7475, 16).store_long(0x8b028b02, 32).store_long(0x7071, 16);
        return b.finalize();
    };
    auto fixed = body(false, false), auction = body(true, false), v4 = body(true, true);
    auto sale = detect(test_method_dispatcher(72748, fixed), true);
    CHECK(sale.interfaces.size() == 1 && std::get<GetGemsNftFixPriceSale::Result>(sale.interfaces[0]).nft_address == address);
    count_is(sale.stats, "indexer.detector.getter_run", 1);
    auto legacy = detect(test_method_dispatcher(72748, auction), true);
    CHECK(legacy.interfaces.size() == 1 && !std::get<GetGemsNftAuction::Result>(legacy.interfaces[0]).activated);
    count_is(legacy.stats, "indexer.detector.getter_run", 1);
    CHECK(detect(test_method_dispatcher(72748, body(true, false, true)), true).interfaces.empty());
    auto both = detect(test_methods_dispatcher({{72748, auction}, {123140, v4}}), true);
    CHECK(both.interfaces.size() == 1 && std::get<GetGemsNftAuction::Result>(both.interfaces[0]).activated == true);
    count_is(both.stats, "indexer.detector.getter_run", 2);
    auto throw11 = vm::CellBuilder().store_long(0xf20b, 16).finalize();
    auto fallback = detect(test_methods_dispatcher({{72748, auction}, {123140, throw11}}), true);
    CHECK(fallback.interfaces.size() == 1 && !std::get<GetGemsNftAuction::Result>(fallback.interfaces[0]).activated);
    count_is(fallback.stats, "indexer.detector.getter_run", 2);

    // The dictionary only lists the legacy getter, but the fallback executes V4.
    auto custom = vm::CellBuilder().store_long(0xff00f4a413LL, 40)
        .store_ref(vm::load_cell_slice(test_method_dispatcher(72748, auction)).prefetch_ref())
        .store_long(0xf4bc30, 24).store_ref(v4).finalize();
    auto detected = detect(custom, true);
    CHECK(detected.interfaces.size() == 1 && std::get<GetGemsNftAuction::Result>(detected.interfaces[0]).activated == true);
}

void check_shared_block_lookup(bool inter_block = false, bool declared_claimed = false) {
    auto parsed = std::make_shared<ParsedBlock>();
    parsed->mc_block_.config_ = test_smc_config(1700000000);
    const auto master = block::StdAddress(0, td::Bits256::ones());
    // The synthetic master derives wallet = owner; two distinct wallets can
    // therefore verify against the same master with different owner arguments.
    auto master_code = test_method_dispatcher(103289, vm::CellBuilder().store_long(0, 8).finalize());
    schema::BlockDataState shard{};
    shard.block_state = test_shard_with_account(master, master_code);
    parsed->mc_block_.shard_blocks_.push_back(shard);
    auto reader = std::make_shared<TestCellDbReader>();
    reader->add(shard.block_state);
    parsed->cell_db_reader_ = reader;
    auto parents = inter_block ? std::make_shared<ParentAccountCache>() : nullptr;
    for (int i = 1; i <= 2; ++i) {
        auto key = td::Bits256::zero();
        (key.bits() + 224).store_uint(i, 32);
        schema::AccountState account{};
        account.account = block::StdAddress(0, key);
        account.last_trans_lt = 100 + i;
        account.timestamp = 1700000000;
        auto body = test_wallet_body(account.account, master);
        account.code = declared_claimed
            ? test_methods_dispatcher({{97026, body}, {122284, vm::CellBuilder().store_long(0x70, 8).finalize()}})
            : test_method_dispatcher(97026, body);
        account.data = vm::CellBuilder().finalize();
        account.code_hash = account.code->get_hash().bits();
        account.data_hash = account.data->get_hash().bits();
        parsed->account_states_.push_back(account);
    }
    g_statistics.generate_report_and_reset();
    unsigned first_reads = 0;
    for (unsigned mc = 100; mc < (inter_block ? 103U : 101U); ++mc) {
      // Fresh per-MC context each time, with unchanged master state.
      auto id = td::Bits256::zero(), prev = td::Bits256::zero();
      (id.bits() + 224).store_uint(mc, 32);
      (prev.bits() + 224).store_uint(mc - 1, 32);
      auto view = parents ? std::make_shared<const ParentAccountView>(parents->advance(mc, id, prev, {})) : nullptr;
      bool finished = false;
      td::actor::TestScheduler scheduler;
      scheduler.run([&]() -> td::actor::Task<> {
        td::actor::create_actor<BlockInterfaceProcessor>("shared_master", parsed,
            td::PromiseCreator::lambda([&](td::Result<ParsedBlockPtr> result) {
                auto block = result.move_as_ok();
                CHECK(block->get_accounts_v2<schema::JettonWalletDataV2>().size() == 2);
                for (const auto& account : block->account_states_) {
                    CHECK(block->token_detection_.at(account.account).jetton_wallet == true);
                    const auto& value = std::get<schema::JettonWalletDataV2>(block->account_interfaces_.at(account.account).at(0));
                    CHECK(value.balance->to_long() == 42 && value.owner == account.account && value.jetton == master);
                    CHECK(!value.mintless_is_claimed.has_value());
                }
                finished = true;
            }), parents, view).release();
        while (!finished) co_await scheduler.wait_sync_work();
        co_return td::Unit{};
      });
      if (mc == 100) first_reads = reader->reads;
      else CHECK(reader->reads == first_reads); // parent getters reused warmed images
    }
    auto report = g_statistics.generate_report_and_reset();
    // v1.4 no longer indexes is_claimed, even for wallets exporting it.
    count_is(report, "indexer.detector.getter_run", inter_block ? 12 : 4);
    count_is(report, "indexer.lookup_account.cache.miss", inter_block ? 3 : 1);
    count_is(report, "indexer.lookup_account.cache.hit", inter_block ? 3 : 1);
    CHECK(report.find("indexer.lookup_account.micros") != std::string::npos);
    if (inter_block) {
      CHECK(parents->state_stats().misses == 1 && parents->state_stats().hits == 2);
      CHECK(parents->cell_stats().computations == first_reads);
    }
    count_is(report, "indexer.lookup_account.error", 0);
}

void check_closed_wallet(bool burn, bool verified) {
    const block::StdAddress wallet(0, td::Bits256::zero()), master(0, td::Bits256::ones());
    auto parsed = std::make_shared<ParsedBlock>();
    parsed->mc_block_.config_ = test_smc_config(1700000000);
    auto master_code = test_method_dispatcher(103289, vm::CellBuilder().store_long(0, 8).finalize());
    schema::BlockDataState shard{};
    shard.block_state = test_shard_with_account(master, master_code);
    parsed->mc_block_.shard_blocks_.push_back(shard);
    auto active = [&](bool matches, int marker) {
        auto code = test_method_dispatcher(97026, test_wallet_body(matches ? wallet : master, master));
        return test_active_account(wallet, code, vm::CellBuilder().store_long(marker, 8).finalize());
    };
    // For a transfer the first pre-state is in CellDB. A closing burn uses
    // the preceding shard block's exact output, even in reverse input order.
    auto before = active(burn || verified, 1);
    auto between = active(!burn || verified, 2);
    auto reader = std::make_shared<TestCellDbReader>();
    reader->add(before);
    parsed->cell_db_reader_ = reader;
    schema::Transaction first{};
    first.account = wallet;
    first.mc_seqno = 100;
    first.lt = 10;
    first.now = 1700000000;
    first.hash = td::Bits256::zero();
    first.orig_status = first.end_status = schema::AccountStatus::active;
    first.account_state_hash_before = before->get_hash().bits();
    first.account_state_hash_after = between->get_hash().bits();
    first.description = schema::TransactionDescr_ord{};
    auto last = first;
    last.lt = 20;
    last.hash = td::Bits256::ones();
    last.prev_trans_lt = first.lt;
    last.end_status = schema::AccountStatus::nonexist;
    last.account_state_hash_before = first.account_state_hash_after;
    last.account_state_hash_after = vm::CellBuilder().store_long(0, 1).finalize()->get_hash().bits();
    auto& operation = burn ? last : first;
    operation.in_msg.emplace();
    operation.in_msg->source = convert::to_raw_address(wallet);
    vm::CellBuilder body;
    body.store_long(burn ? 0x595f07bc : 0x0f8a7ea5, 32).store_long(7, 64).store_long(1, 4).store_long(42, 8);
    if (!burn) body.append_cellslice(vm::load_cell_slice(test_address_cell(master)));
    body.append_cellslice(vm::load_cell_slice(test_address_cell(wallet))).store_long(0, 1);
    if (!burn) body.store_zeroes(4 + 1);
    operation.in_msg->body = body.finalize();

    schema::Block mc{};
    mc.workchain = -1;
    mc.seqno = 100;
    mc.mc_block_workchain = -1;
    mc.mc_block_seqno = 100;
    mc.gen_utime = first.now;
    parsed->blocks_.push_back(mc);
    for (auto* tx : {&last, &first}) {
        auto block = mc;
        block.workchain = 0;
        block.seqno = tx->lt;
        block.transactions.push_back(*tx);
        parsed->blocks_.push_back(std::move(block));
    }
    schema::AccountState closed{};
    closed.account = wallet;
    closed.last_trans_lt = last.lt;
    closed.hash = last.account_state_hash_after;
    closed.account_status = "nonexist";
    parsed->account_states_.push_back(closed);
    parsed->account_states_.push_back(ParseQuery::parse_account(between, first.now, first.hash, first.lt).move_as_ok());
    bool finished = false;
    td::actor::TestScheduler scheduler;
    scheduler.run([&]() -> td::actor::Task<> {
        td::actor::create_actor<BlockInterfaceProcessor>("closing_wallet", parsed,
            td::PromiseCreator::lambda([&](td::Result<ParsedBlockPtr> result) {
                CHECK(result.is_ok());
                finished = true;
            })).release();
        while (!finished) co_await scheduler.wait_sync_work();
        co_return td::Unit{};
    });
    CHECK(parsed->account_interfaces_.at(wallet).empty() && parsed->contract_methods_.empty());
    CHECK(parsed->get_accounts_v2<schema::JettonWalletDataV2>().empty());
    auto history = account_history::collect_states(100, *parsed).move_as_ok();
    CHECK(history.jetton_wallets.size() == 1 && history.jetton_wallets[0].existing == false);
    CHECK(history.jetton_wallets[0].last_tx_lt == last.lt);
    ActionDetector detector(100, parsed, td::Promise<ParsedBlockPtr>());
    detector.process_tx(first);
    detector.process_tx(last);
    CHECK(parsed->events_.size() == (verified ? 1 : 0));
    if (!verified) return;
    auto check = [&](const auto& event) {
        CHECK(event.transaction_hash == operation.hash && !event.transaction_aborted);
        CHECK(event.jetton_master == convert::to_raw_address(master));
        CHECK(event.amount->to_long() == 42 && event.query_id == 7);
    };
    if (burn) check(std::get<schema::JettonBurn>(parsed->events_[0]));
    else check(std::get<schema::JettonTransfer>(parsed->events_[0]));
}

}  // namespace

void check_detector_caches() {
    check_filter();
    check_metadata();
    check_getgems();
    check_shared_block_lookup();
    check_shared_block_lookup(true);
    check_shared_block_lookup(false, true);
    for (bool burn : {false, true}) {
        check_closed_wallet(burn, true);
        check_closed_wallet(burn, false);
    }
}
