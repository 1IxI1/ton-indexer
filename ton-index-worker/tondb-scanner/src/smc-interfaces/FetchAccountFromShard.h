#pragma once
#include <block/block.h>
#include <td/actor/actor.h>
#include <mc-config.h>
#include <optional>

#include "IndexData.h"
#include "AccountLookupContext.h"


using AllShardStates = std::vector<td::Ref<vm::Cell>>;

// Synchronous entry point for direct callers.
td::Result<schema::AccountState> lookup_account(const AllShardStates& shard_states,
                                                const block::StdAddress& address,
                                                AccountLookupContext* context = nullptr);

// Never run a follower's getter on the loading actor. Its continuation belongs
// to the requesting actor even when the lookup completes immediately.
template<class Actor, class Callback>
void lookup_account_async(const AllShardStates& roots, const block::StdAddress& address,
                          AccountLookupContext* context, td::actor::ActorId<Actor> self, Callback callback) {
    if (!context || !context->matches(roots)) {
        callback(lookup_account(roots, address));
        return;
    }
    context->lookup_async(address, td::PromiseCreator::lambda(
        [self, callback = std::move(callback)](td::Result<schema::AccountState> result) mutable {
            td::actor::send_lambda(self, [callback = std::move(callback), result = std::move(result)]() mutable {
                callback(std::move(result));
            });
        }));
}

// Found = engaged; absent from the covering dictionary or account_none = nullopt.
// Missing shard coverage, unpack failure or an unknown account tag = error.
td::Result<std::optional<schema::AccountState>> try_lookup_account(const AllShardStates& shard_states,
                                                                   const block::StdAddress& address);

class FetchAccountFromShardV2: public td::actor::Actor {
private:
  AllShardStates shard_states_;
  block::StdAddress address_;
  td::Promise<schema::AccountState> promise_;
public:
  FetchAccountFromShardV2(AllShardStates shard_states, block::StdAddress address, td::Promise<schema::AccountState> promise)
    : shard_states_(shard_states), address_(address), promise_(std::move(promise)) {
  }

  void start_up() override;
};
