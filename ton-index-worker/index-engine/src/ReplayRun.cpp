#include "ReplayRun.h"

#include <algorithm>

namespace mch {

bool snapshot_usable(const SnapshotInfo &s, std::uint32_t next_seqno, std::uint32_t oldest_available) {
  const auto floor = std::max(oldest_available, std::uint32_t{1});
  return std::uint64_t{s.seqno} + 1 >= floor && s.seqno < next_seqno;
}

ReplayRun live_bounds(std::uint32_t next_seqno, std::uint32_t pg_next_seqno,
                      std::uint32_t oldest_available, std::optional<SnapshotInfo> snapshot,
                      std::uint32_t prewarm) {
  ReplayRun run;
  const auto floor = std::max(oldest_available, std::uint32_t{1});
  run.no_insert_below = std::max(next_seqno, std::uint32_t{1});
  run.classify_from = std::max(pg_next_seqno, std::uint32_t{1});
  run.scan_from = run.no_insert_below;
  if (snapshot && snapshot_usable(*snapshot, run.no_insert_below, floor)) {
    run.scan_from = std::clamp(snapshot->oldest_healthy, floor, snapshot->seqno + 1);
  } else if (floor < run.no_insert_below) {
    run.scan_from -= std::min(prewarm, run.no_insert_below - floor);
  }
  return run;
}

}  // namespace mch
