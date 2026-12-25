#pragma once

#include "InsertManagerBase.h"
#include "PostgresBatch.h"
#include "Storage.h"

struct HistoryEvents;
// Rows borrow events from the parsed blocks. Keep them alive and unchanged
// through populate_history; the resulting COPY batch owns its encoded data.
std::shared_ptr<HistoryEvents> prepare_history_events(const std::vector<InsertTaskStruct>& tasks);

void populate_history(PostgresTableTarget target, const std::vector<InsertTaskStruct>& tasks,
                      const HistoryEvents& events, bool direct_copy, bool gramstat,
                      storage::Bodies bodies = storage::Bodies::ByHash);

PreparedCopyBatch prepare_history(const std::vector<InsertTaskStruct>& tasks, bool force,
                                  storage::Bodies bodies);
