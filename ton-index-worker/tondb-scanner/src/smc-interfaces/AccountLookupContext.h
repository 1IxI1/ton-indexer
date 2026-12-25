#pragma once

#include "crypto/block/block.h"
#include "MemoCache.h"
#include "td/actor/actor.h"

namespace schema { struct AccountState; }
namespace vm { class CellDbReader; }
class ParentAccountCache;
struct ParentAccountView;

// Owned by one block's detector group, never shared across different snapshots.
// The implementation retains shard headers and bounded positive/negative
// lookups for this snapshot. PImpl avoids IndexData/InterfacesDetector's
// circular header dependency.
class AccountLookupContext {
 public:
  explicit AccountLookupContext(std::vector<td::Ref<vm::Cell>> roots,
      std::shared_ptr<ParentAccountCache> parents = {}, std::shared_ptr<const ParentAccountView> view = {},
      std::shared_ptr<vm::CellDbReader> reader = {});
  ~AccountLookupContext();

  bool matches(const std::vector<td::Ref<vm::Cell>>& roots) const;
  td::Result<schema::AccountState> lookup(const block::StdAddress& address);
  // The first caller loads inline; followers return without waiting for it.
  void lookup_async(const block::StdAddress& address, td::Promise<schema::AccountState> promise);
  memo::Stats stats() const;

 private:
  struct Impl;
  std::unique_ptr<Impl> impl_;
};
