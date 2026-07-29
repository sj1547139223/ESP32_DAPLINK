#pragma once

#include <cstddef>
#include <cstdint>

namespace debug_rpc {

constexpr uint16_t kProtocolVersion = 0x0100;
constexpr size_t kMaxPayload = 2048;

enum Command : uint8_t {
    kInfo = 0x00,
    kConnect = 0x01,
    kDisconnect = 0x02,
    kReset = 0x03,
    kHalt = 0x04,
    kRun = 0x05,
    kStep = 0x06,
    kReadState = 0x07,
    kReadMemory = 0x10,
    kWriteMemory = 0x11,
    kReadRegisters = 0x12,
    kWriteRegisters = 0x13,
    kSetBreakpoint = 0x20,
    kClearBreakpoint = 0x21,
    kRunTo = 0x22,
    kWait32 = 0x30,
    kExecuteBatch = 0x31,
};

enum Status : uint8_t {
    kOk = 0,
    kInvalidRequest = 1,
    kTargetError = 2,
    kTimeout = 3,
    kBusy = 4,
    kUnsupported = 5,
    kResponseTooLarge = 6,
};

// Request:  seq_le32, command, payload...
// Response: seq_le32, command, status, payload...
size_t process(const uint8_t *request, size_t request_len,
               uint8_t *response, size_t response_capacity);

} // namespace debug_rpc
