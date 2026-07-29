"""Unit and loopback TCP integration tests for mock_flash_service.py."""

from __future__ import annotations

import hashlib
import socket
import struct
import threading
import unittest
import zlib

from mock_flash_service import (
    ALGO_CACHED,
    ALGO_HAVE,
    ALGO_NEED,
    CMD_ALGO_DATA,
    CMD_ALGO_DECLARE,
    CMD_ALGO_END,
    CMD_FLASH_ABORT,
    CMD_FLASH_BEGIN,
    CMD_FLASH_DATA,
    CMD_FLASH_END,
    FLASH_F_ALL,
    MockFlashServer,
    STATE_ABORTED,
    STATE_COMPLETE,
    STATE_RECEIVING,
    STATUS_BOUNDS,
    STATUS_CHUNK_CRC,
    STATUS_IMAGE_CRC,
    STATUS_IMAGE_SHA256,
    STATUS_ALGO,
    STATUS_OK,
    STATUS_ORDER,
    STATUS_SESSION,
    STATUS_SIZE,
)


def crc32(data):
    return zlib.crc32(data) & 0xFFFFFFFF


class FlashClient:
    def __init__(self, host, port):
        self.sock = socket.create_connection((host, port), timeout=2)
        self.sequence = 0

    def close(self):
        self.sock.close()

    def _recv_exact(self, length):
        data = bytearray()
        while len(data) < length:
            part = self.sock.recv(length - len(data))
            if not part:
                raise EOFError("flash service closed the connection")
            data.extend(part)
        return bytes(data)

    def request(self, command, payload=b"", fragment=False):
        self.sequence += 1
        frame = struct.pack("<IB", self.sequence, command) + payload
        wire = struct.pack(">H", len(frame)) + frame
        if fragment:
            # Exercise recv_exact with deliberately fragmented TCP writes.
            for byte in wire:
                self.sock.sendall(bytes([byte]))
        else:
            self.sock.sendall(wire)
        length = struct.unpack(">H", self._recv_exact(2))[0]
        response = self._recv_exact(length)
        sequence, response_command, status = struct.unpack_from("<IBB", response)
        self_test = (sequence, response_command)
        expected = (self.sequence, command)
        if self_test != expected:
            raise AssertionError(f"response identity {self_test!r} != {expected!r}")
        return status, response[6:]

    def begin(self, session, start, image, flags=FLASH_F_ALL, fragment=False,
              algorithms=(), clock_hz=0):
        payload = struct.pack("<IIIII", session, start, len(image), crc32(image), flags)
        if algorithms:
            payload += struct.pack("<II", clock_hz, len(algorithms)) + b"".join(algorithms)
        return self.request(CMD_FLASH_BEGIN, payload, fragment=fragment)

    def algo_declare(self, image, *, digest=None, name="fixture.FLM",
                     flash_start=0x08000000, flash_size=0x20000,
                     ram_start=0x20000000, ram_size=0x8000,
                     rw_base=0xFFFFFFFF, target_core=4, abi_flags=1):
        digest = hashlib.sha256(image).digest() if digest is None else digest
        encoded_name = name.encode("utf-8")
        payload = digest + struct.pack(
            "<IIIIIIIIIH", len(image), crc32(image), flash_start, flash_size,
            ram_start, ram_size, rw_base, target_core, abi_flags, len(encoded_name)
        ) + encoded_name
        return digest, self.request(CMD_ALGO_DECLARE, payload)

    def algo_data(self, digest, offset, data, supplied_crc=None):
        value = crc32(data) if supplied_crc is None else supplied_crc
        return self.request(CMD_ALGO_DATA, digest + struct.pack("<II", offset, value) + data)

    def algo_end(self, digest, image, supplied_crc=None):
        value = crc32(image) if supplied_crc is None else supplied_crc
        return self.request(CMD_ALGO_END, digest + struct.pack("<I", value))

    def data(self, session, offset, data, supplied_crc=None):
        chunk_crc = crc32(data) if supplied_crc is None else supplied_crc
        return self.request(
            CMD_FLASH_DATA, struct.pack("<III", session, offset, chunk_crc) + data
        )

    def end(self, session, image, supplied_sha=None, supplied_crc=None):
        digest = hashlib.sha256(image).digest() if supplied_sha is None else supplied_sha
        final_crc = crc32(image) if supplied_crc is None else supplied_crc
        return self.request(CMD_FLASH_END, struct.pack("<II", session, final_crc) + digest)

    def abort(self, session):
        return self.request(CMD_FLASH_ABORT, struct.pack("<I", session))


class MockFlashServiceTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = MockFlashServer(("127.0.0.1", 0), max_image_size=1024 * 1024)
        cls.thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        cls.thread.start()
        cls.address = cls.server.server_address

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()
        cls.thread.join(timeout=2)

    def setUp(self):
        # Every test begins a new session, which legally replaces COMPLETE/ABORTED.
        self.client = FlashClient(*self.address)

    def tearDown(self):
        self.client.close()

    def test_happy_path_records_image_and_all_simulated_operations(self):
        session = 0x11223344
        start = 0x08000000
        image = bytes((index * 37 + 11) & 0xFF for index in range(39584))
        status, reply = self.client.begin(session, start, image, fragment=True)
        self.assertEqual(status, STATUS_OK)
        self.assertEqual(struct.unpack("<III", reply), (STATE_RECEIVING, 0, start))

        offset = 0
        while offset < len(image):
            chunk = image[offset:offset + 1024]
            status, reply = self.client.data(session, offset, chunk)
            self.assertEqual(status, STATUS_OK)
            next_offset = offset + len(chunk)
            self.assertEqual(
                struct.unpack("<III", reply),
                (STATE_RECEIVING, next_offset, start + next_offset),
            )
            offset = next_offset

        status, reply = self.client.end(session, image)
        self.assertEqual(status, STATUS_OK)
        state, size, final_crc, verify_ok = struct.unpack_from("<IIII", reply)
        self.assertEqual((state, size, final_crc, verify_ok),
                         (STATE_COMPLETE, len(image), crc32(image), 1))
        self.assertEqual(reply[16:], hashlib.sha256(image).digest())

        flash = self.server.flash
        self.assertEqual(flash.final_image, image)
        self.assertEqual(flash.stats["erase_ops"], 1)
        self.assertEqual(flash.stats["erase_bytes"], len(image))
        self.assertEqual(flash.stats["program_ops"], (len(image) + 1023) // 1024)
        self.assertEqual(flash.stats["program_bytes"], len(image))
        self.assertEqual(flash.stats["verify_ops"], 1)
        self.assertEqual(flash.stats["verify_bytes"], len(image))

    def test_algorithm_upload_cache_hit_and_flash_reference(self):
        algorithm = b"\x7fELF" + bytes((i * 17 + 3) & 0xFF for i in range(4092))
        digest, (status, reply) = self.client.algo_declare(algorithm)
        self.assertEqual(status, STATUS_OK)
        self.assertEqual(struct.unpack("<III", reply), (ALGO_NEED, 0, len(algorithm)))
        offset = 0
        while offset < len(algorithm):
            chunk = algorithm[offset:offset + 777]
            status, reply = self.client.algo_data(digest, offset, chunk)
            self.assertEqual(status, STATUS_OK)
            offset += len(chunk)
            self.assertEqual(struct.unpack("<II", reply), (ALGO_NEED, offset))
        status, reply = self.client.algo_end(digest, algorithm)
        self.assertEqual(status, STATUS_OK)
        self.assertEqual(struct.unpack("<III", reply),
                         (ALGO_CACHED, len(algorithm), crc32(algorithm)))

        # A second declaration exercises the cache-hit path and sends no DATA.
        same_digest, (status, reply) = self.client.algo_declare(algorithm)
        self.assertEqual(same_digest, digest)
        self.assertEqual(status, STATUS_OK)
        self.assertEqual(struct.unpack("<III", reply),
                         (ALGO_HAVE, len(algorithm), len(algorithm)))

        image = b"application-image-with-cached-flm"
        status, _ = self.client.begin(0xA160, 0x08000000, image,
                                      algorithms=[digest], clock_hz=8_000_000)
        self.assertEqual(status, STATUS_OK)
        self.assertEqual(self.client.data(0xA160, 0, image)[0], STATUS_OK)
        self.assertEqual(self.client.end(0xA160, image)[0], STATUS_OK)
        self.assertEqual(self.server.flash.algorithm_hashes, [digest])
        self.assertEqual(self.server.flash.clock_hz, 8_000_000)
        self.assertEqual(self.server.flash.algorithm_cache_hits, 1)
        self.assertEqual(self.server.flash.algorithm_cache_misses, 1)

    def test_flash_begin_rejects_algorithm_range_gap(self):
        algorithm = b"\x7fELF" + b"range-fixture" * 20
        digest, (status, _) = self.client.algo_declare(
            algorithm, flash_start=0x08000000, flash_size=0x1000
        )
        self.assertEqual(status, STATUS_OK)
        self.assertEqual(self.client.algo_data(digest, 0, algorithm)[0], STATUS_OK)
        self.assertEqual(self.client.algo_end(digest, algorithm)[0], STATUS_OK)
        image = bytes(0x1001)
        status, _ = self.client.begin(0xA162, 0x08000000, image,
                                      algorithms=[digest], clock_hz=8_000_000)
        self.assertEqual(status, STATUS_ALGO)

    def test_flash_begin_rejects_uncached_algorithm(self):
        image = b"application"
        missing = hashlib.sha256(b"missing flm").digest()
        status, _ = self.client.begin(0xA161, 0x08000000, image,
                                      algorithms=[missing], clock_hz=8_000_000)
        self.assertEqual(status, STATUS_ALGO)

    def test_foreign_session_is_rejected_without_aborting_owner(self):
        image = b"owner-session-image"
        owner = 101
        self.assertEqual(self.client.begin(owner, 0x08000000, image)[0], STATUS_OK)
        status, _ = self.client.data(owner + 1, 0, image)
        self.assertEqual(status, STATUS_SESSION)
        self.assertEqual(self.server.flash.state, STATE_RECEIVING)
        self.assertEqual(self.client.data(owner, 0, image)[0], STATUS_OK)
        self.assertEqual(self.client.end(owner, image)[0], STATUS_OK)

    def test_bad_order_aborts_and_new_begin_recovers(self):
        image = b"0123456789"
        self.assertEqual(self.client.begin(201, 0x1000, image)[0], STATUS_OK)
        status, _ = self.client.data(201, 1, image)
        self.assertEqual(status, STATUS_ORDER)
        self.assertEqual(self.server.flash.state, STATE_ABORTED)

        self.assertEqual(self.client.begin(202, 0x2000, image)[0], STATUS_OK)
        self.assertEqual(self.client.data(202, 0, image)[0], STATUS_OK)
        self.assertEqual(self.client.end(202, image)[0], STATUS_OK)

    def test_bad_chunk_crc_and_bad_final_sha_abort(self):
        image = b"crc-and-sha-validation"
        self.assertEqual(self.client.begin(301, 0x3000, image)[0], STATUS_OK)
        status, _ = self.client.data(301, 0, image, supplied_crc=crc32(image) ^ 1)
        self.assertEqual(status, STATUS_CHUNK_CRC)
        self.assertEqual(self.server.flash.state, STATE_ABORTED)

        self.assertEqual(self.client.begin(302, 0x3000, image)[0], STATUS_OK)
        self.assertEqual(self.client.data(302, 0, image)[0], STATUS_OK)
        status, _ = self.client.end(302, image, supplied_sha=b"\x00" * 32)
        self.assertEqual(status, STATUS_IMAGE_SHA256)
        self.assertEqual(self.server.flash.state, STATE_ABORTED)

    def test_bounds_incomplete_size_and_final_crc_abort(self):
        image = b"declared-size-and-final-crc"
        self.assertEqual(self.client.begin(351, 0x3500, image)[0], STATUS_OK)
        status, _ = self.client.data(351, 0, image + b"overrun")
        self.assertEqual(status, STATUS_BOUNDS)
        self.assertEqual(self.server.flash.state, STATE_ABORTED)

        self.assertEqual(self.client.begin(352, 0x3500, image)[0], STATUS_OK)
        self.assertEqual(self.client.data(352, 0, image[:-1])[0], STATUS_OK)
        status, _ = self.client.end(352, image)
        self.assertEqual(status, STATUS_SIZE)
        self.assertEqual(self.server.flash.state, STATE_ABORTED)

        self.assertEqual(self.client.begin(353, 0x3500, image)[0], STATUS_OK)
        self.assertEqual(self.client.data(353, 0, image)[0], STATUS_OK)
        status, _ = self.client.end(353, image, supplied_crc=crc32(image) ^ 1)
        self.assertEqual(status, STATUS_IMAGE_CRC)
        self.assertEqual(self.server.flash.state, STATE_ABORTED)

    def test_explicit_abort(self):
        image = b"partial transaction"
        self.assertEqual(self.client.begin(401, 0x4000, image)[0], STATUS_OK)
        self.assertEqual(self.client.data(401, 0, image[:4])[0], STATUS_OK)
        status, reply = self.client.abort(401)
        self.assertEqual(status, STATUS_OK)
        self.assertEqual(struct.unpack("<I", reply)[0], STATE_ABORTED)
        self.assertEqual(self.server.flash.state, STATE_ABORTED)
        self.assertEqual(self.server.flash.final_image, None)


if __name__ == "__main__":
    unittest.main(verbosity=2)
