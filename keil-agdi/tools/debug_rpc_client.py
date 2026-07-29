"""Client for the ESP-DAP high-level debug endpoint on localhost:3244."""

from __future__ import annotations

import argparse
import socket
import struct
import threading


CMD_INFO = 0x00
CMD_CONNECT = 0x01
CMD_DISCONNECT = 0x02
CMD_RESET = 0x03
CMD_HALT = 0x04
CMD_RUN = 0x05
CMD_STEP = 0x06
CMD_READ_STATE = 0x07
CMD_READ_MEMORY = 0x10
CMD_WRITE_MEMORY = 0x11
CMD_READ_REGISTERS = 0x12
CMD_WRITE_REGISTERS = 0x13
CMD_SET_BREAKPOINT = 0x20
CMD_CLEAR_BREAKPOINT = 0x21
CMD_WAIT32 = 0x30
CMD_EXECUTE_BATCH = 0x31


class DebugRpcError(RuntimeError):
    def __init__(self, command: int, status: int, payload: bytes):
        super().__init__(f"debug RPC command 0x{command:02X} failed, status={status}, data={payload.hex()}")
        self.command = command
        self.status = status
        self.payload = payload


class DebugRpcClient:
    def __init__(self, host="127.0.0.1", port=3244, timeout=35.0):
        self.host = host
        self.port = int(port)
        self.timeout = timeout
        self._socket = None
        self._sequence = 1
        self._lock = threading.Lock()

    def connect_transport(self):
        if self._socket is None:
            self._socket = socket.create_connection((self.host, self.port), self.timeout)
            self._socket.settimeout(self.timeout)
        return self

    def close(self):
        if self._socket is not None:
            try:
                self._socket.close()
            finally:
                self._socket = None

    def __enter__(self):
        return self.connect_transport()

    def __exit__(self, *_):
        self.close()

    def _recv_exact(self, length):
        data = bytearray()
        while len(data) < length:
            part = self._socket.recv(length - len(data))
            if not part:
                raise ConnectionError("debug RPC connection closed")
            data.extend(part)
        return bytes(data)

    def request(self, command: int, payload=b"", *, allow_error=False):
        with self._lock:
            self.connect_transport()
            sequence = self._sequence
            self._sequence = (self._sequence + 1) & 0xFFFFFFFF or 1
            body = struct.pack("<IB", sequence, command) + payload
            self._socket.sendall(struct.pack(">H", len(body)) + body)
            size = struct.unpack(">H", self._recv_exact(2))[0]
            response = self._recv_exact(size)
            if len(response) < 6:
                raise ConnectionError("short debug RPC response")
            got_sequence, got_command, status = struct.unpack_from("<IBB", response)
            if got_sequence != sequence or got_command != command:
                raise ConnectionError("debug RPC response correlation mismatch")
            data = response[6:]
            if status and not allow_error:
                raise DebugRpcError(command, status, data)
            return status, data

    def info(self):
        _, data = self.request(CMD_INFO)
        version, max_payload, capabilities = struct.unpack("<HHI", data)
        return {"version": version, "max_payload": max_payload, "capabilities": capabilities}

    def attach(self):
        _, data = self.request(CMD_CONNECT)
        return struct.unpack("<I", data)[0]

    def detach(self):
        self.request(CMD_DISCONNECT)

    def reset(self, halt=False):
        self.request(CMD_RESET, bytes([bool(halt)]))

    def halt(self, timeout_ms=250):
        self.request(CMD_HALT, struct.pack("<I", timeout_ms))

    def run(self):
        self.request(CMD_RUN)

    def step(self, timeout_ms=250):
        self.request(CMD_STEP, struct.pack("<I", timeout_ms))

    def state(self):
        _, data = self.request(CMD_READ_STATE)
        return struct.unpack("<I", data)[0]

    def read_memory(self, address, length):
        result = bytearray()
        while length:
            amount = min(length, 1024)
            _, data = self.request(CMD_READ_MEMORY, struct.pack("<IH", address, amount))
            if len(data) != amount:
                raise ConnectionError("short memory response")
            result.extend(data)
            address += amount
            length -= amount
        return bytes(result)

    def write_memory(self, address, data):
        data = memoryview(data)
        while data:
            chunk = data[:1024]
            self.request(CMD_WRITE_MEMORY, struct.pack("<I", address) + chunk.tobytes())
            address += len(chunk)
            data = data[len(chunk):]

    def read_registers(self, mask=0x1FFFF):
        _, data = self.request(CMD_READ_REGISTERS, struct.pack("<I", mask))
        returned_mask = struct.unpack_from("<I", data)[0]
        pos = 4
        values = {}
        for reg in range(21):
            if returned_mask & (1 << reg):
                values[reg] = struct.unpack_from("<I", data, pos)[0]
                pos += 4
        return values

    def write_registers(self, values):
        entries = list(values.items())
        if len(entries) > 255:
            raise ValueError("too many registers")
        payload = bytearray([len(entries)])
        for reg, value in entries:
            payload.extend(struct.pack("<BI", reg, value))
        self.request(CMD_WRITE_REGISTERS, payload)

    def set_breakpoint(self, slot, address):
        self.request(CMD_SET_BREAKPOINT, struct.pack("<BI", slot, address))

    def clear_breakpoint(self, slot):
        self.request(CMD_CLEAR_BREAKPOINT, bytes([slot]))

    def wait32(self, address, mask, expected, timeout_ms=1000, interval_us=100):
        status, data = self.request(
            CMD_WAIT32,
            struct.pack("<IIIII", address, mask, expected, timeout_ms, interval_us),
            allow_error=True,
        )
        last = struct.unpack("<I", data)[0]
        if status:
            raise DebugRpcError(CMD_WAIT32, status, data)
        return last


def main():
    parser = argparse.ArgumentParser(description="ESP-DAP high-level debug client")
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=3244)
    sub = parser.add_subparsers(dest="command", required=True)
    for name in ("info", "attach", "detach", "halt", "run", "step", "state"):
        sub.add_parser(name)
    read = sub.add_parser("read")
    read.add_argument("address", type=lambda x: int(x, 0))
    read.add_argument("length", type=lambda x: int(x, 0))
    regs = sub.add_parser("regs")
    regs.add_argument("--mask", type=lambda x: int(x, 0), default=0x1FFFF)
    args = parser.parse_args()

    with DebugRpcClient(args.host, args.port) as client:
        if args.command == "info": print(client.info())
        elif args.command == "attach": print(f"DPIDR=0x{client.attach():08X}")
        elif args.command == "detach": client.detach()
        elif args.command == "halt": client.halt()
        elif args.command == "run": client.run()
        elif args.command == "step": client.step()
        elif args.command == "state": print(f"DHCSR=0x{client.state():08X}")
        elif args.command == "read": print(client.read_memory(args.address, args.length).hex(" "))
        elif args.command == "regs":
            for reg, value in client.read_registers(args.mask).items():
                print(f"R{reg}=0x{value:08X}")


if __name__ == "__main__":
    main()
