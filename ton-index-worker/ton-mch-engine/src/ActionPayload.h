#pragma once

#include "ActionBuild.h"

#include <string>
#include <string_view>

namespace mch {

std::string encode_action_payload(const Action &action);

// COPY and Redis consume the view synchronously. Borrow the classified row's
// bytes or own a fresh encoding for an ad hoc row (including unknown/rescue).
// Keep both the action and this result alive while using the view.
struct ActionPayloadBytes {
  std::string_view cached;
  std::string generated;

  operator std::string_view() const {
    return cached.empty() ? std::string_view(generated) : cached;
  }
};

ActionPayloadBytes action_payload_bytes(const Action &action);

}  // namespace mch
