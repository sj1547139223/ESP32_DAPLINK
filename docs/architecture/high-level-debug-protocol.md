# ESP-DAP high-level debug protocol v1.0

Relay channel `0x06` carries target-level operations. The relay server forwards
the channel unchanged.

## Framing

```text
relay request:  u32le sequence | u8 command | payload
relay response: u32le sequence | u8 command | u8 status | payload
local request:  u16be length | relay request body
local response: u16be length | relay response body
```

The local AGDI endpoint is `127.0.0.1:3244`. Sequence zero is reserved. Maximum
command data is 1024 bytes; host clients split larger memory operations.

## Status

| Value | Meaning |
|---:|---|
| 0 | success |
| 1 | invalid request |
| 2 | target/SWD error |
| 3 | target-side timeout |
| 4 | executor busy |
| 5 | unsupported command |
| 6 | response exceeds negotiated size |

## Commands

| ID | Name | Request | Success response |
|---:|---|---|---|
| `00` | INFO | empty | `version:u16, max_payload:u16, caps:u32` |
| `01` | CONNECT | empty | `DPIDR:u32` |
| `02` | DISCONNECT | empty | empty |
| `03` | RESET | `halt_after:u8` | empty |
| `04` | HALT | `timeout_ms:u32` | empty |
| `05` | RUN | empty | empty |
| `06` | STEP | `timeout_ms:u32` | empty |
| `07` | READ_STATE | empty | `DHCSR:u32` |
| `10` | READ_MEMORY | `address:u32, length:u16` | bytes |
| `11` | WRITE_MEMORY | `address:u32, bytes` | empty |
| `12` | READ_REGISTERS | `mask:u32` | `mask:u32, values...` |
| `13` | WRITE_REGISTERS | `count:u8, (reg:u8,value:u32)...` | empty |
| `20` | SET_BREAKPOINT | `slot:u8, address:u32` | empty |
| `21` | CLEAR_BREAKPOINT | `slot:u8` | empty |
| `30` | WAIT32 | `address,mask,expected,timeout_ms,interval_us` | last value |
| `31` | EXECUTE_BATCH | `count, (command,length,payload)...` | sub-results |

Registers 0-15 represent R0-PC and register 16 is xPSR. Register selectors
17-20 follow the Cortex-M debug register transfer selector.
