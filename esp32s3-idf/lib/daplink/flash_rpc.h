#pragma once

#include <cstddef>
#include <cstdint>
#include <vector>

namespace flash_rpc {

using ProgressSink = bool (*)(uint32_t sequence, uint32_t phase,
                              uint32_t address, uint32_t completed,
                              uint32_t total, void *context);

void set_progress_sink(ProgressSink sink, void *context);

/// Process one body from the host Flash RPC framing:
/// request  = sequence:u32le, command:u8, payload
/// response = sequence:u32le, command:u8, status:u8, payload
bool process_frame(const uint8_t *request, size_t request_size,
                   std::vector<uint8_t> &response);

/// Clear a partial image/algorithm upload while retaining completed FLM cache.
void abort_active_transactions();

} // namespace flash_rpc
