import os
import socket
import struct
import sys
import threading
import unittest

sys.path.insert(0, os.path.dirname(__file__))
from debug_rpc_client import DebugRpcClient, CMD_INFO, CMD_READ_MEMORY


class FakeEndpoint:
    def __init__(self):
        self.server = socket.socket()
        self.server.bind(("127.0.0.1", 0))
        self.server.listen(1)
        self.port = self.server.getsockname()[1]
        self.thread = threading.Thread(target=self.run, daemon=True)

    @staticmethod
    def recv_exact(conn, length):
        data = b""
        while len(data) < length:
            data += conn.recv(length - len(data))
        return data

    def start(self):
        self.thread.start()

    def run(self):
        conn, _ = self.server.accept()
        with conn:
            while True:
                header = conn.recv(2)
                if not header:
                    break
                body = self.recv_exact(conn, struct.unpack(">H", header)[0])
                seq, command = struct.unpack_from("<IB", body)
                if command == CMD_INFO:
                    data = struct.pack("<HHI", 0x100, 1024, 0x3F)
                elif command == CMD_READ_MEMORY:
                    address, length = struct.unpack_from("<IH", body, 5)
                    data = bytes((address + i) & 0xFF for i in range(length))
                else:
                    data = b""
                response = struct.pack("<IBB", seq, command, 0) + data
                conn.sendall(struct.pack(">H", len(response)) + response)


class DebugRpcClientTest(unittest.TestCase):
    def setUp(self):
        self.endpoint = FakeEndpoint()
        self.endpoint.start()
        self.client = DebugRpcClient(port=self.endpoint.port)

    def tearDown(self):
        self.client.close()
        self.endpoint.server.close()

    def test_info(self):
        self.assertEqual(self.client.info()["max_payload"], 1024)

    def test_chunked_memory_read(self):
        data = self.client.read_memory(0x20000000, 1500)
        self.assertEqual(len(data), 1500)
        self.assertEqual(data[:4], b"\x00\x01\x02\x03")
        self.assertEqual(data[1024:1028], b"\x00\x01\x02\x03")


if __name__ == "__main__":
    unittest.main()
