"""Transactional PC flash-service fixture used by the AGDI prototype.

The wire format intentionally follows ``mock_remote_probe.py`` so that the
32-bit AGDI DLL can use the same small framing implementation:

* request:  ``length:u16be, sequence:u32le, command:u8, payload``
* response: ``length:u16be, sequence:u32le, command:u8, status:u8, payload``

Flash command payloads are documented by ``FlashService.execute`` below.  A
transaction is strictly sequential; DATA offsets must equal the number of
bytes already accepted.  CRC32 values are unsigned IEEE/zlib CRC32 values and
the SHA-256 field is the raw 32-byte digest.
"""

from __future__ import annotations

import argparse
import collections
import hashlib
import socketserver
import struct
import threading
import zlib


CMD_FLASH_BEGIN = 0x40
CMD_FLASH_DATA = 0x41
CMD_FLASH_END = 0x42
CMD_FLASH_ABORT = 0x43
CMD_ALGO_DECLARE = 0x44
CMD_ALGO_DATA = 0x45
CMD_ALGO_END = 0x46

STATUS_OK = 0
STATUS_INVALID = 1
STATUS_BAD_STATE = 2
STATUS_SESSION = 3
STATUS_ORDER = 4
STATUS_BOUNDS = 5
STATUS_CHUNK_CRC = 6
STATUS_SIZE = 7
STATUS_IMAGE_CRC = 8
STATUS_IMAGE_SHA256 = 9
STATUS_ALGO = 10

ALGO_HAVE = 1
ALGO_NEED = 2
ALGO_CACHED = 3

STATE_IDLE = 0
STATE_RECEIVING = 1
STATE_COMPLETE = 2
STATE_ABORTED = 3

FLASH_F_ERASE = 1 << 0
FLASH_F_PROGRAM = 1 << 1
FLASH_F_VERIFY = 1 << 2
FLASH_F_ALL = FLASH_F_ERASE | FLASH_F_PROGRAM | FLASH_F_VERIFY

DEFAULT_PORT = 3245
MAX_FRAME = 0xFFFF
DEFAULT_MAX_IMAGE_SIZE = 64 * 1024 * 1024


class FlashFault(Exception):
    """A command-level error returned to the client without dropping TCP."""

    def __init__(self, status: int, message: str):
        super().__init__(message)
        self.status = status
        self.payload = message.encode("utf-8", "replace")


class FlashService:
    """Single-probe transactional flash model.

    Payloads (all integers little-endian)::

      FLASH_BEGIN: session:u32, start:u32, total:u32, image_crc32:u32, flags:u32
      FLASH_DATA:  session:u32, offset:u32, chunk_crc32:u32, data:bytes
      FLASH_END:   session:u32, image_crc32:u32, image_sha256:bytes[32]
      FLASH_ABORT: session:u32
      ALGO_DECLARE: sha256[32], nine metadata u32 values, name_len:u16, name
      ALGO_DATA: sha256[32], offset:u32, chunk_crc32:u32, data
      ALGO_END: sha256[32], file_crc32:u32

    Successful BEGIN/DATA replies contain ``state, next_offset, next_address``
    as three u32 values.  END returns ``state, size, crc32, verify_ok`` followed
    by the raw SHA-256 digest.  ABORT returns the state as one u32 value.

    A new BEGIN is accepted from IDLE, COMPLETE, or ABORTED.  Integrity,
    ordering, bounds, and final-size failures abort the active transaction.
    A foreign session ID is rejected but does not disturb the active session.
    """

    def __init__(self, max_image_size: int = DEFAULT_MAX_IMAGE_SIZE):
        self.lock = threading.RLock()
        self.max_image_size = max_image_size
        self.state = STATE_IDLE
        self.session = None
        self.start = 0
        self.total_size = 0
        self.expected_crc32 = 0
        self.flags = 0
        self.buffer = bytearray()
        self.final_image = None
        self.final_crc32 = None
        self.final_sha256 = None
        self.abort_reason = None
        self.command_counts = collections.Counter()
        self.stats = self._new_stats()
        self.events = []
        # Algorithm cache intentionally survives image transactions.  It models
        # the future probe-side hash cache; pending uploads can be resumed by a
        # repeated ALGO_DECLARE carrying identical metadata.
        self.algorithm_cache = {}
        self.algorithm_uploads = {}
        self.algorithm_cache_hits = 0
        self.algorithm_cache_misses = 0
        self.clock_hz = 0
        self.algorithm_hashes = []
        self.expected_sha256 = None
        self.image_cache = None
        self.image_cache_hits = 0
        self.image_cache_misses = 0

    @staticmethod
    def _new_stats():
        return {
            "erase_ops": 0,
            "erase_bytes": 0,
            "program_ops": 0,
            "program_bytes": 0,
            "verify_ops": 0,
            "verify_bytes": 0,
        }

    @staticmethod
    def _crc32(data: bytes) -> int:
        return zlib.crc32(data) & 0xFFFFFFFF

    def _abort(self, status: int, reason: str):
        self.state = STATE_ABORTED
        self.abort_reason = reason
        self.events.append(("ABORTED", self.session, reason))
        raise FlashFault(status, reason)

    def _require_receiving(self, session: int):
        if self.state != STATE_RECEIVING:
            raise FlashFault(STATUS_BAD_STATE, "no flash transaction is receiving")
        if session != self.session:
            raise FlashFault(STATUS_SESSION, "flash session does not match")

    def execute(self, command: int, payload: bytes) -> bytes:
        with self.lock:
            self.command_counts[command] += 1

            if command == CMD_ALGO_DECLARE:
                if len(payload) < 70:
                    raise FlashFault(STATUS_INVALID, "ALGO_DECLARE payload is too short")
                digest = payload[:32]
                values = struct.unpack_from("<IIIIIIIIIH", payload, 32)
                (file_size, file_crc32, flash_start, flash_size, ram_start,
                 ram_size, rw_base, target_core, abi_flags, name_len) = values
                if len(payload) != 70 + name_len:
                    raise FlashFault(STATUS_INVALID, "ALGO_DECLARE name length mismatch")
                try:
                    name = payload[70:].decode("utf-8")
                except UnicodeDecodeError:
                    raise FlashFault(STATUS_INVALID, "ALGO_DECLARE name is not UTF-8")
                metadata = {
                    "digest": digest, "file_size": file_size, "file_crc32": file_crc32,
                    "flash_start": flash_start, "flash_size": flash_size,
                    "ram_start": ram_start, "ram_size": ram_size, "rw_base": rw_base,
                    "target_core": target_core, "abi_flags": abi_flags, "name": name,
                }
                cached = self.algorithm_cache.get(digest)
                if cached is not None:
                    comparable = dict(cached["metadata"])
                    if comparable != metadata:
                        raise FlashFault(STATUS_ALGO, "cached algorithm metadata differs")
                    self.algorithm_cache_hits += 1
                    self.events.append(("ALGO_HAVE", digest.hex(), file_size, name))
                    return struct.pack("<III", ALGO_HAVE, file_size, file_size)
                pending = self.algorithm_uploads.get(digest)
                if pending is not None and pending["metadata"] != metadata:
                    raise FlashFault(STATUS_ALGO, "pending algorithm metadata differs")
                if pending is None:
                    pending = {"metadata": metadata, "buffer": bytearray()}
                    self.algorithm_uploads[digest] = pending
                    self.algorithm_cache_misses += 1
                received = len(pending["buffer"])
                self.events.append(("ALGO_NEED", digest.hex(), received, file_size, name))
                return struct.pack("<III", ALGO_NEED, received, file_size)

            if command == CMD_ALGO_DATA:
                if len(payload) <= 40:
                    raise FlashFault(STATUS_INVALID, "ALGO_DATA payload is too short")
                digest = payload[:32]
                offset, chunk_crc32 = struct.unpack_from("<II", payload, 32)
                pending = self.algorithm_uploads.get(digest)
                if pending is None:
                    raise FlashFault(STATUS_ALGO, "algorithm upload was not declared")
                data = payload[40:]
                buffer = pending["buffer"]
                metadata = pending["metadata"]
                if offset != len(buffer):
                    raise FlashFault(STATUS_ORDER, "ALGO_DATA offset is not sequential")
                if offset + len(data) > metadata["file_size"]:
                    raise FlashFault(STATUS_BOUNDS, "ALGO_DATA exceeds declared size")
                if self._crc32(data) != chunk_crc32:
                    raise FlashFault(STATUS_CHUNK_CRC, "ALGO_DATA CRC32 mismatch")
                buffer.extend(data)
                self.events.append(("ALGO_DATA", digest.hex(), offset, len(data)))
                return struct.pack("<II", ALGO_NEED, len(buffer))

            if command == CMD_ALGO_END:
                if len(payload) != 36:
                    raise FlashFault(STATUS_INVALID, "ALGO_END payload must be 36 bytes")
                digest = payload[:32]
                supplied_crc32 = struct.unpack_from("<I", payload, 32)[0]
                pending = self.algorithm_uploads.get(digest)
                if pending is None:
                    raise FlashFault(STATUS_ALGO, "algorithm upload was not declared")
                metadata = pending["metadata"]
                image = bytes(pending["buffer"])
                actual_crc32 = self._crc32(image)
                if len(image) != metadata["file_size"]:
                    raise FlashFault(STATUS_SIZE, "algorithm file size mismatch")
                if actual_crc32 != metadata["file_crc32"] or actual_crc32 != supplied_crc32:
                    raise FlashFault(STATUS_IMAGE_CRC, "algorithm CRC32 mismatch")
                if hashlib.sha256(image).digest() != digest:
                    raise FlashFault(STATUS_IMAGE_SHA256, "algorithm SHA-256 mismatch")
                if not image.startswith(b"\x7fELF"):
                    raise FlashFault(STATUS_ALGO, "algorithm is not an ELF FLM image")
                self.algorithm_cache[digest] = {"metadata": metadata, "image": image}
                del self.algorithm_uploads[digest]
                self.events.append(("ALGO_CACHED", digest.hex(), len(image), actual_crc32))
                return struct.pack("<III", ALGO_CACHED, len(image), actual_crc32)

            if command == CMD_FLASH_BEGIN:
                if len(payload) < 20:
                    raise FlashFault(STATUS_INVALID, "FLASH_BEGIN payload is too short")
                session, start, total, image_crc32, flags = struct.unpack_from("<IIIII", payload)
                clock_hz = 0
                algorithm_hashes = []
                image_sha256 = None
                if len(payload) != 20:
                    if len(payload) < 28:
                        raise FlashFault(STATUS_INVALID, "FLASH_BEGIN v2 payload is too short")
                    clock_hz, algo_count = struct.unpack_from("<II", payload, 20)
                    legacy_size = 28 + algo_count * 32
                    if len(payload) not in (legacy_size, legacy_size + 32):
                        raise FlashFault(STATUS_INVALID, "FLASH_BEGIN algorithm list mismatch")
                    algorithm_hashes = [payload[28+i*32:60+i*32] for i in range(algo_count)]
                    image_sha256 = payload[legacy_size:legacy_size + 32] or None
                    missing = [digest.hex() for digest in algorithm_hashes
                               if digest not in self.algorithm_cache]
                    if missing:
                        raise FlashFault(STATUS_ALGO, "FLASH_BEGIN references uncached algorithm")
                if self.state == STATE_RECEIVING:
                    raise FlashFault(STATUS_BAD_STATE, "another flash transaction is receiving")
                if total > self.max_image_size:
                    raise FlashFault(STATUS_BOUNDS, "flash image exceeds service limit")
                if start + total > 0x1_0000_0000:
                    raise FlashFault(STATUS_BOUNDS, "flash address range wraps u32")
                if algorithm_hashes and total:
                    cursor = start
                    for digest in sorted(
                        algorithm_hashes,
                        key=lambda item: self.algorithm_cache[item]["metadata"]["flash_start"],
                    ):
                        metadata = self.algorithm_cache[digest]["metadata"]
                        algo_start = metadata["flash_start"]
                        algo_end = algo_start + metadata["flash_size"]
                        if algo_end <= cursor:
                            continue
                        if algo_start > cursor:
                            break
                        cursor = max(cursor, algo_end)
                        if cursor >= start + total:
                            break
                    if cursor < start + total:
                        raise FlashFault(
                            STATUS_ALGO,
                            "FLASH_BEGIN image range is not covered by cached algorithms",
                        )

                self.state = STATE_RECEIVING
                self.session = session
                self.start = start
                self.total_size = total
                self.expected_crc32 = image_crc32
                self.flags = flags
                self.clock_hz = clock_hz
                self.algorithm_hashes = algorithm_hashes
                self.expected_sha256 = image_sha256
                cache_hit = bool(
                    image_sha256 and self.image_cache and
                    self.image_cache["start"] == start and
                    self.image_cache["size"] == total and
                    self.image_cache["crc32"] == image_crc32 and
                    self.image_cache["sha256"] == image_sha256
                )
                if cache_hit:
                    self.buffer = bytearray(self.image_cache["image"])
                    self.image_cache_hits += 1
                else:
                    self.buffer = bytearray()
                    if image_sha256:
                        self.image_cache_misses += 1
                self.final_image = None
                self.final_crc32 = None
                self.final_sha256 = None
                self.abort_reason = None
                self.stats = self._new_stats()
                if flags & FLASH_F_ERASE:
                    self.stats["erase_ops"] = 1
                    self.stats["erase_bytes"] = total
                self.events.append(("FLASH_BEGIN", session, start, total, image_crc32,
                                    flags, clock_hz, [x.hex() for x in algorithm_hashes],
                                    "HIT" if cache_hit else "MISS"))
                received = total if cache_hit else 0
                return struct.pack("<III", self.state, received, start + received)

            if command == CMD_FLASH_DATA:
                if len(payload) < 12:
                    raise FlashFault(STATUS_INVALID, "FLASH_DATA payload is shorter than 12 bytes")
                session, offset, chunk_crc32 = struct.unpack_from("<III", payload)
                self._require_receiving(session)
                data = payload[12:]
                if not data:
                    self._abort(STATUS_INVALID, "FLASH_DATA chunk is empty")
                if offset != len(self.buffer):
                    self._abort(STATUS_ORDER, "FLASH_DATA offset is not the next sequential offset")
                if offset + len(data) > self.total_size:
                    self._abort(STATUS_BOUNDS, "FLASH_DATA exceeds declared image size")
                if self._crc32(data) != chunk_crc32:
                    self._abort(STATUS_CHUNK_CRC, "FLASH_DATA CRC32 mismatch")

                self.buffer.extend(data)
                if self.flags & FLASH_F_PROGRAM:
                    self.stats["program_ops"] += 1
                    self.stats["program_bytes"] += len(data)
                self.events.append(("FLASH_DATA", session, offset, len(data), chunk_crc32))
                next_offset = len(self.buffer)
                return struct.pack("<III", self.state, next_offset, self.start + next_offset)

            if command == CMD_FLASH_END:
                if len(payload) != 40:
                    raise FlashFault(STATUS_INVALID, "FLASH_END payload must be 40 bytes")
                session, end_crc32 = struct.unpack_from("<II", payload)
                expected_sha256 = payload[8:40]
                self._require_receiving(session)
                if len(self.buffer) != self.total_size:
                    self._abort(STATUS_SIZE, "received image size differs from FLASH_BEGIN")

                image = bytes(self.buffer)
                actual_crc32 = self._crc32(image)
                actual_sha256 = hashlib.sha256(image).digest()
                if actual_crc32 != self.expected_crc32 or actual_crc32 != end_crc32:
                    self._abort(STATUS_IMAGE_CRC, "final image CRC32 mismatch")
                if actual_sha256 != expected_sha256:
                    self._abort(STATUS_IMAGE_SHA256, "final image SHA-256 mismatch")

                if self.flags & FLASH_F_VERIFY:
                    self.stats["verify_ops"] = 1
                    self.stats["verify_bytes"] = len(image)
                self.final_image = image
                self.final_crc32 = actual_crc32
                self.final_sha256 = actual_sha256
                self.image_cache = {
                    "start": self.start, "size": len(image), "crc32": actual_crc32,
                    "sha256": actual_sha256, "image": image,
                }
                self.state = STATE_COMPLETE
                self.events.append(("FLASH_END", session, len(image), actual_crc32,
                                    actual_sha256.hex()))
                return struct.pack(
                    "<IIII32s", self.state, len(image), actual_crc32, 1, actual_sha256
                )

            if command == CMD_FLASH_ABORT:
                if len(payload) != 4:
                    raise FlashFault(STATUS_INVALID, "FLASH_ABORT payload must be 4 bytes")
                session = struct.unpack("<I", payload)[0]
                self._require_receiving(session)
                self.state = STATE_ABORTED
                self.abort_reason = "client requested abort"
                self.events.append(("FLASH_ABORT", session, len(self.buffer)))
                return struct.pack("<I", self.state)

            raise FlashFault(STATUS_INVALID, "unknown flash command")


class FlashRpcHandler(socketserver.BaseRequestHandler):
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
            if length < 5 or length > MAX_FRAME:
                return
            frame = self.recv_exact(self.request, length)
            if frame is None:
                return
            sequence, command = struct.unpack_from("<IB", frame)
            try:
                data = self.server.flash.execute(command, frame[5:])
                status = STATUS_OK
            except FlashFault as fault:
                status, data = fault.status, fault.payload
            response = struct.pack("<IBB", sequence, command, status) + data
            self.request.sendall(struct.pack(">H", len(response)) + response)


class MockFlashServer(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True

    def __init__(self, address, *, max_image_size=DEFAULT_MAX_IMAGE_SIZE):
        super().__init__(address, FlashRpcHandler)
        self.flash = FlashService(max_image_size=max_image_size)


def main():
    parser = argparse.ArgumentParser(description="ESP-DAP transactional PC mock flash service")
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=DEFAULT_PORT)
    parser.add_argument("--max-image-size", type=int, default=DEFAULT_MAX_IMAGE_SIZE)
    args = parser.parse_args()
    with MockFlashServer((args.host, args.port), max_image_size=args.max_image_size) as server:
        print(f"Mock Flash Service ready: {args.host}:{server.server_address[1]}", flush=True)
        server.serve_forever()


if __name__ == "__main__":
    main()
