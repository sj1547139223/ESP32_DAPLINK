"""Local target-level RPC fixture for ESP-DAP development.

This process replaces the remote probe during the first validation phase.  It
models sparse target memory, Cortex-M core registers, run control and hardware
breakpoints on the same 127.0.0.1:3244 framing consumed by EspDapAgdi.dll.
"""

from __future__ import annotations

import argparse
import collections
import socketserver
import struct
import threading
import time

from debug_rpc_client import (
    CMD_CLEAR_BREAKPOINT,
    CMD_CONNECT,
    CMD_DISCONNECT,
    CMD_EXECUTE_BATCH,
    CMD_HALT,
    CMD_INFO,
    CMD_READ_MEMORY,
    CMD_READ_REGISTERS,
    CMD_READ_STATE,
    CMD_RESET,
    CMD_RUN,
    CMD_SET_BREAKPOINT,
    CMD_STEP,
    CMD_WAIT32,
    CMD_WRITE_MEMORY,
    CMD_WRITE_REGISTERS,
    DebugRpcClient,
)

STATUS_OK = 0
STATUS_INVALID = 1
STATUS_TARGET = 2
STATUS_TIMEOUT = 3
STATUS_BUSY = 4
STATUS_UNSUPPORTED = 5
STATUS_TOO_LARGE = 6

PROTOCOL_VERSION = 0x0100
MAX_DATA = 2048
CAPABILITIES = 0x3F
DPIDR = 0x2BA01477
DHCSR_DEBUGEN = 1 << 0
DHCSR_REGRDY = 1 << 16
DHCSR_HALTED = 1 << 17


class RpcFault(Exception):
    def __init__(self, status, payload=b""):
        super().__init__(status)
        self.status = status
        self.payload = payload


class MockTarget:
    def __init__(self):
        self.lock = threading.RLock()
        self.memory = {}
        self.registers = [0] * 21
        self.registers[13] = 0x20010000
        self.registers[15] = 0x08000100
        self.registers[16] = 0x01000000
        self.breakpoints = {}
        self.command_counts = collections.Counter()
        self.connected = False
        self.halted = True

    @staticmethod
    def _u32(data, offset=0):
        return struct.unpack_from("<I", data, offset)[0]

    def read_memory(self, address, length):
        return bytes(self.memory.get(address + i, 0) for i in range(length))

    def write_memory(self, address, data):
        for i, value in enumerate(data):
            self.memory[address + i] = value

    def execute(self, command, payload, *, allow_batch=True):
        with self.lock:
            self.command_counts[command] += 1
            if command == CMD_INFO:
                if payload:
                    raise RpcFault(STATUS_INVALID)
                return struct.pack("<HHI", PROTOCOL_VERSION, MAX_DATA, CAPABILITIES)

            if command == CMD_CONNECT:
                if payload:
                    raise RpcFault(STATUS_INVALID)
                self.connected = True
                return struct.pack("<I", DPIDR)

            if command == CMD_DISCONNECT:
                if payload:
                    raise RpcFault(STATUS_INVALID)
                self.connected = False
                return b""

            if not self.connected:
                raise RpcFault(STATUS_TARGET, b"not connected")

            if command == CMD_RESET:
                if len(payload) != 1:
                    raise RpcFault(STATUS_INVALID)
                self.registers[15] = 0x08000100
                self.registers[16] = 0x01000000
                self.halted = bool(payload[0] & 1)
                return b""

            if command == CMD_HALT:
                if len(payload) != 4:
                    raise RpcFault(STATUS_INVALID)
                self.halted = True
                return b""

            if command == CMD_RUN:
                if payload:
                    raise RpcFault(STATUS_INVALID)
                self.halted = False
                if self.breakpoints:
                    pc = self.registers[15] & ~1
                    addresses = sorted(self.breakpoints.values())
                    self.registers[15] = next((x for x in addresses if x >= pc), addresses[0])
                    self.halted = True
                return b""

            if command == CMD_STEP:
                if len(payload) != 4 or not self.halted:
                    raise RpcFault(STATUS_TARGET)
                self.registers[15] = (self.registers[15] & ~1) + 2
                self.halted = True
                return b""

            if command == CMD_READ_STATE:
                if payload:
                    raise RpcFault(STATUS_INVALID)
                state = DHCSR_DEBUGEN | DHCSR_REGRDY
                if self.halted:
                    state |= DHCSR_HALTED
                return struct.pack("<I", state)

            if command == CMD_READ_MEMORY:
                if len(payload) != 6:
                    raise RpcFault(STATUS_INVALID)
                address, length = struct.unpack("<IH", payload)
                if length > MAX_DATA:
                    raise RpcFault(STATUS_TOO_LARGE)
                return self.read_memory(address, length)

            if command == CMD_WRITE_MEMORY:
                if len(payload) < 4 or len(payload) - 4 > MAX_DATA:
                    raise RpcFault(STATUS_INVALID)
                address = self._u32(payload)
                self.write_memory(address, payload[4:])
                return b""

            if command == CMD_READ_REGISTERS:
                if len(payload) != 4:
                    raise RpcFault(STATUS_INVALID)
                mask = self._u32(payload) & ((1 << 21) - 1)
                values = b"".join(
                    struct.pack("<I", self.registers[reg])
                    for reg in range(21) if mask & (1 << reg)
                )
                return struct.pack("<I", mask) + values

            if command == CMD_WRITE_REGISTERS:
                if not payload or len(payload) != 1 + payload[0] * 5:
                    raise RpcFault(STATUS_INVALID)
                for offset in range(1, len(payload), 5):
                    reg, value = struct.unpack_from("<BI", payload, offset)
                    if reg >= 21:
                        raise RpcFault(STATUS_INVALID)
                    self.registers[reg] = value
                return b""

            if command == CMD_SET_BREAKPOINT:
                if len(payload) != 5:
                    raise RpcFault(STATUS_INVALID)
                slot, address = struct.unpack("<BI", payload)
                if slot >= 8:
                    raise RpcFault(STATUS_TARGET)
                self.breakpoints[slot] = address & ~1
                # Model a running core eventually reaching a comparator that
                # was installed after CMD_RUN. This exercises AGDI's extended
                # live-breakpoint path rather than only pre-run breakpoints.
                if not self.halted:
                    self.registers[15] = address & ~1
                    self.halted = True
                return b""

            if command == CMD_CLEAR_BREAKPOINT:
                if len(payload) != 1:
                    raise RpcFault(STATUS_INVALID)
                self.breakpoints.pop(payload[0], None)
                return b""

            if command == CMD_WAIT32:
                if len(payload) != 20:
                    raise RpcFault(STATUS_INVALID)
                address, mask, expected, timeout_ms, interval_us = struct.unpack("<IIIII", payload)
                deadline = time.monotonic() + timeout_ms / 1000
                last = 0
                while True:
                    last = struct.unpack("<I", self.read_memory(address, 4))[0]
                    if last & mask == expected:
                        return struct.pack("<I", last)
                    if time.monotonic() >= deadline:
                        raise RpcFault(STATUS_TIMEOUT, struct.pack("<I", last))
                    time.sleep(min(max(interval_us / 1_000_000, 0.0001), 0.01))

            if command == CMD_EXECUTE_BATCH:
                if not allow_batch or not payload:
                    raise RpcFault(STATUS_INVALID)
                count = payload[0]
                in_pos = 1
                output = bytearray([count])
                for _ in range(count):
                    if in_pos + 3 > len(payload):
                        raise RpcFault(STATUS_INVALID)
                    sub_command, sub_length = struct.unpack_from("<BH", payload, in_pos)
                    in_pos += 3
                    if in_pos + sub_length > len(payload):
                        raise RpcFault(STATUS_INVALID)
                    try:
                        sub_data = self.execute(
                            sub_command, payload[in_pos:in_pos + sub_length], allow_batch=False
                        )
                        sub_status = STATUS_OK
                    except RpcFault as fault:
                        sub_status, sub_data = fault.status, fault.payload
                    output.extend(struct.pack("<BBH", sub_command, sub_status, len(sub_data)))
                    output.extend(sub_data)
                    in_pos += sub_length
                if in_pos != len(payload):
                    raise RpcFault(STATUS_INVALID)
                return bytes(output)

            raise RpcFault(STATUS_UNSUPPORTED)


class RpcHandler(socketserver.BaseRequestHandler):
    @staticmethod
    def recv_exact(sock, length):
        data = bytearray()
        while len(data) < length:
            chunk = sock.recv(length - len(data))
            if not chunk:
                return None
            data.extend(chunk)
        return bytes(data)

    def handle(self):
        while True:
            header = self.recv_exact(self.request, 2)
            if header is None:
                return
            length = struct.unpack(">H", header)[0]
            if length < 5 or length > 4096:
                return
            frame = self.recv_exact(self.request, length)
            if frame is None:
                return
            sequence, command = struct.unpack_from("<IB", frame)
            try:
                data = self.server.target.execute(command, frame[5:])
                status = STATUS_OK
            except RpcFault as fault:
                status, data = fault.status, fault.payload
            response = struct.pack("<IBB", sequence, command, status) + data
            self.request.sendall(struct.pack(">H", len(response)) + response)


class MockProbeServer(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True

    def __init__(self, address):
        super().__init__(address, RpcHandler)
        self.target = MockTarget()


def run_self_test():
    server = MockProbeServer(("127.0.0.1", 0))
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        with DebugRpcClient(port=server.server_address[1]) as client:
            info = client.info()
            assert info == {"version": PROTOCOL_VERSION, "max_payload": MAX_DATA,
                            "capabilities": CAPABILITIES}
            assert client.attach() == DPIDR

            firmware = struct.pack("<II", 0x20010000, 0x08000101) + bytes(
                (i * 17) & 0xFF for i in range(1492)
            )
            client.write_memory(0x08000000, firmware)
            assert client.read_memory(0x08000000, len(firmware)) == firmware

            client.write_memory(0x20000020, struct.pack("<I", 0x12345678))
            assert struct.unpack("<I", client.read_memory(0x20000020, 4))[0] == 0x12345678

            client.write_registers({0: 0xA5A5A5A5, 15: 0x08000100, 16: 0x01000000})
            client.step()
            registers = client.read_registers((1 << 0) | (1 << 15) | (1 << 16))
            assert registers[0] == 0xA5A5A5A5
            assert registers[15] == 0x08000102

            client.set_breakpoint(1, 0x08000110)
            client.run()
            assert client.state() & DHCSR_HALTED
            assert client.read_registers(1 << 15)[15] == 0x08000110
            client.clear_breakpoint(1)
            client.detach()
    finally:
        server.shutdown()
        server.server_close()
    print("PASS: mock probe download/debug/step/register/memory/breakpoint workflow")


def main():
    parser = argparse.ArgumentParser(description="ESP-DAP local mock remote probe")
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=3244)
    parser.add_argument("--self-test", action="store_true")
    args = parser.parse_args()
    if args.self_test:
        run_self_test()
        return
    with MockProbeServer((args.host, args.port)) as server:
        print(f"Mock Remote Probe ready: {args.host}:{server.server_address[1]}", flush=True)
        server.serve_forever()


if __name__ == "__main__":
    main()
