#include "NftSale.h"
#include "convert-utils.h"
#include "execute-smc.h"
#include "parse_contract_methods.h"


GetGemsNftFixPriceSale::GetGemsNftFixPriceSale(block::StdAddress address, 
                       td::Ref<vm::Cell> code_cell,
                       td::Ref<vm::Cell> data_cell, 
                       AllShardStates shard_states,
                       std::shared_ptr<block::ConfigInfo> config,
                       td::Promise<Result> promise) :
  address_(std::move(address)), code_cell_(std::move(code_cell)), data_cell_(std::move(data_cell)),
  shard_states_(std::move(shard_states)), config_(std::move(config)), promise_(std::move(promise)) {}

td::Result<GetGemsNftFixPriceSale::Result> GetGemsNftFixPriceSale::detect(
    const block::StdAddress& address, const td::Ref<vm::Cell>& code_cell,
    const td::Ref<vm::Cell>& data_cell, const std::shared_ptr<block::ConfigInfo>& config) {
  return GetGemsSaleProbe(address, code_cell, data_cell, config, nullptr).fixed_price();
}

td::Status GetGemsSaleProbe::load_sale() {
  if (code_.is_null() || data_.is_null()) {
    return td::Status::Error("Code or data null");
  }
  if (methods_ && methods_->exhaustive && !methods_->has(72748)) {
    return td::Status::Error("get_sale_data is not exported");
  }
  if (!sale_) {
    // Both formats have the same 11-entry prefix. Additional fields are
    // checked only for auctions; fixed-price contracts may add extensions.
    using T = vm::StackEntry::Type;
    sale_.emplace(execute_smc_method<11>(address_, code_, data_, config_, "get_sale_data", {},
        {T::t_int, T::t_int, T::t_int, T::t_slice, T::t_slice, T::t_slice, T::t_int, T::t_slice,
         T::t_int, T::t_slice, T::t_int}));
  }
  if (sale_->is_error()) return sale_->error().clone();
  return td::Status::OK();
}

td::Result<GetGemsNftFixPriceSale::Result> GetGemsSaleProbe::fixed_price() {
  TRY_STATUS(load_sale());
  const auto& stack = sale_->ok();
  GetGemsNftFixPriceSale::Result data;
  data.address = address_;
  if (stack[0].as_int()->to_long() != 0x46495850) {
    return td::Status::Error("get_sale_data: invalid magic");
  }
  data.is_complete = stack[1].as_int()->to_long() != 0;
  data.created_at = stack[2].as_int()->to_long();
  auto marketplace_address = convert::to_optional_std_address(stack[3].as_slice());
  if (marketplace_address.is_error()) {
    return marketplace_address.move_as_error_prefix("marketplace address parsing failed: ");
  }
  data.marketplace_address = marketplace_address.move_as_ok();
  auto nft_address = convert::to_std_address(stack[4].as_slice());
  if (nft_address.is_error()) {
    return nft_address.move_as_error_prefix("nft address parsing failed: ");
  }
  data.nft_address = nft_address.move_as_ok();

  auto nft_owner_address_cs = stack[5].as_slice();
  if (nft_owner_address_cs->size() == 2 && nft_owner_address_cs->prefetch_ulong(2) == 0) {
    data.nft_owner_address = std::nullopt;
  } else {
    auto nft_owner_address = convert::to_std_address(stack[5].as_slice());
    if (nft_owner_address.is_error()) {
      return nft_owner_address.move_as_error_prefix("nft owner address parsing failed: ");
    }
    data.nft_owner_address = nft_owner_address.move_as_ok();
  }

  data.full_price = stack[6].as_int();
  auto marketplace_fee_address = convert::to_optional_std_address(stack[7].as_slice());
  if (marketplace_fee_address.is_error()) {
    return marketplace_fee_address.move_as_error_prefix("marketplace fee address parsing failed: ");
  }
  data.marketplace_fee_address = marketplace_fee_address.move_as_ok();
  data.marketplace_fee = stack[8].as_int();
  auto royalty_address = convert::to_optional_std_address(stack[9].as_slice());
  if (royalty_address.is_error()) {
    return royalty_address.move_as_error_prefix("royalty address parsing failed: ");
  }
  data.royalty_address = royalty_address.move_as_ok();
  data.royalty_amount = stack[10].as_int();

  return data;
}

void GetGemsNftFixPriceSale::start_up() {
  promise_.set_result(detect(address_, code_cell_, data_cell_, config_));
  stop();
}

GetGemsNftAuction::GetGemsNftAuction(block::StdAddress address, 
                       td::Ref<vm::Cell> code_cell,
                       td::Ref<vm::Cell> data_cell, 
                       AllShardStates shard_states,
                       std::shared_ptr<block::ConfigInfo> config,
                       td::Promise<Result> promise) :
  address_(std::move(address)), code_cell_(std::move(code_cell)), data_cell_(std::move(data_cell)),
  shard_states_(std::move(shard_states)), config_(std::move(config)), promise_(std::move(promise)) {}

td::Result<GetGemsNftAuction::Result> GetGemsNftAuction::detect(
    const block::StdAddress& address, const td::Ref<vm::Cell>& code_cell,
    const td::Ref<vm::Cell>& data_cell, const std::shared_ptr<block::ConfigInfo>& config) {
  auto methods = get_contract_method_info(code_cell, config.get());
  return GetGemsSaleProbe(address, code_cell, data_cell, config,
                          methods.is_ok() ? methods.ok().get() : nullptr).auction();
}

td::Result<GetGemsNftAuction::Result> GetGemsSaleProbe::auction() {
  if (code_.is_null() || data_.is_null()) {
    return td::Status::Error("Code or data null");
  }

  using T = vm::StackEntry::Type;
  std::optional<std::vector<vm::StackEntry>> v4;
  if (!methods_ || !methods_->exhaustive || methods_->has(123140)) {
    auto result = execute_smc_method<26>(address_, code_, data_, config_, "get_auction_data_v4", {},
        {T::t_int, T::t_int, T::t_int, T::t_slice, T::t_slice, T::t_slice, T::t_int, T::t_slice,
         T::t_int, T::t_slice, T::t_int, T::t_int, T::t_slice, T::t_int, T::t_int, T::t_int,
         T::t_int, T::t_int, T::t_int, T::t_int, T::t_int, T::t_int, T::t_slice, T::t_slice,
         T::t_int, T::t_int});
    if (result.is_ok()) v4 = result.move_as_ok();
  }

  if (!v4) {
    TRY_STATUS(load_sale());
    const auto& legacy = sale_->ok();
    if (legacy[0].as_int()->to_long() != 0x415543 || legacy.size() < 20) {
      return td::Status::Error("get_sale_data: invalid auction result");
    }
    for (size_t i = 11; i < 20; ++i) {
      if (legacy[i].type() != (i == 12 ? T::t_slice : T::t_int)) {
        return td::Status::Error("get_sale_data: unexpected auction field type");
      }
    }
  }
  // Fields 1..19 have the same layout in both versions.
  const auto& stack = v4 ? *v4 : sale_->ok();
  GetGemsNftAuction::Result data;
  data.address = address_;
  data.end = stack[1].as_int()->to_long() != 0;
  data.end_time = stack[2].as_int()->to_long();
  auto marketplace_address = convert::to_std_address(stack[3].as_slice());
  if (marketplace_address.is_error()) {
    return marketplace_address.move_as_error_prefix("marketplace address parsing failed: ");
  }
  data.mp_addr = marketplace_address.move_as_ok();
  auto nft_address = convert::to_std_address(stack[4].as_slice());
  if (nft_address.is_error()) {
    return nft_address.move_as_error_prefix("nft address parsing failed: ");
  }
  data.nft_addr = nft_address.move_as_ok();
  auto nft_owner_address_cs = stack[5].as_slice();
  if (nft_owner_address_cs->size() == 2 && nft_owner_address_cs->prefetch_ulong(2) == 0) {
    data.nft_owner = std::nullopt;
  } else {
    auto nft_owner_address = convert::to_std_address(stack[5].as_slice());
    if (nft_owner_address.is_error()) {
      return nft_owner_address.move_as_error_prefix("nft owner address parsing failed: ");
    }
    data.nft_owner = nft_owner_address.move_as_ok();
  }
  data.last_bid = stack[6].as_int();
  auto last_member_address_cs = stack[7].as_slice();
  if (last_member_address_cs->size() == 2 && last_member_address_cs->prefetch_ulong(2) == 0) {
    data.last_member = std::nullopt;
  } else {
    auto last_member_address = convert::to_std_address(stack[7].as_slice());
    if (last_member_address.is_error()) {
      return last_member_address.move_as_error_prefix("last member address parsing failed: ");
    }
    data.last_member = last_member_address.move_as_ok();
  }
  data.min_step = stack[8].as_int()->to_long();
  auto mp_fee_address = convert::to_std_address(stack[9].as_slice());
  if (mp_fee_address.is_error()) {
    return mp_fee_address.move_as_error_prefix("marketplace fee address parsing failed: ");
  }
  data.mp_fee_addr = mp_fee_address.move_as_ok();
  data.mp_fee_factor = stack[10].as_int()->to_long();
  data.mp_fee_base = stack[11].as_int()->to_long();
  auto royalty_fee_address = convert::to_std_address(stack[12].as_slice());
  if (royalty_fee_address.is_error()) {
    return royalty_fee_address.move_as_error_prefix("royalty fee address parsing failed: ");
  }
  data.royalty_fee_addr = royalty_fee_address.move_as_ok();
  data.royalty_fee_factor = stack[13].as_int()->to_long();
  data.royalty_fee_base = stack[14].as_int()->to_long();
  data.max_bid = stack[15].as_int();
  data.min_bid = stack[16].as_int();
  data.created_at = stack[17].as_int()->to_long();
  data.last_bid_at = stack[18].as_int()->to_long();
  data.is_canceled = stack[19].as_int()->to_long() != 0;

  if (v4) {
    data.activated = stack[0].as_int()->to_long() != 0;
    data.step_time = stack[20].as_int()->to_long();
    TRY_RESULT_ASSIGN(data.last_query_id, convert::to_uint64(stack[21].as_int()));
    TRY_RESULT_ASSIGN(data.jetton_wallet, convert::to_optional_std_address(stack[22].as_slice()));
    TRY_RESULT_ASSIGN(data.jetton_master, convert::to_optional_std_address(stack[23].as_slice()));
    data.is_broken_state = stack[24].as_int()->to_long() != 0;
    data.public_key = stack[25].as_int();
  }
  return data;
}

void GetGemsNftAuction::start_up() {
  promise_.set_result(detect(address_, code_cell_, data_cell_, config_));
  stop();
}
