"""Unit tests: ordered DAP pipeline + Packet Count reporting in daplink_tool.

Run:  python test_pipeline_order.py
"""

import asyncio
import queue
import sys

import daplink_tool as dt


class FakeWriter:
    def __init__(self):
        self.chunks = []

    def write(self, data):
        self.chunks.append(bytes(data))

    async def drain(self):
        pass

    def close(self):
        pass


def make_engine():
    eng = dt.BridgeEngine(queue.Queue(), queue.Queue(), queue.Queue())
    eng._running = True
    eng._paired = True
    return eng


async def test_packet_count_reported_as_pipeline():
    eng = make_engine()
    w = FakeWriter()
    ok = await eng._process_el_command(bytes([0x00, 0xFE]), w)
    assert ok, "0xFE command should succeed"
    assert w.chunks == [bytes([0x00, 0x01, dt.MAX_DAP_PIPELINE])], w.chunks
    assert dt.MAX_DAP_PIPELINE == 4
    print("PASS: DAP_Info(0xFE) reports Packet Count = 4")


async def test_ordered_pipeline_out_of_order_device():
    """4th device response completes first; Keil must still see 1,2,3,4."""
    eng = make_engine()
    w = FakeWriter()
    delays = {1: 0.08, 2: 0.04, 3: 0.02, 4: 0.0}  # reverse completion order
    responses = {i: bytes([0x05, i, 0x01]) for i in delays}

    async def fake_forward(data):
        idx = data[1]
        await asyncio.sleep(delays[idx])
        return responses[idx]

    eng._forward_dap_cmd = fake_forward
    eng._predict_dap_response = staticmethod(lambda c, d: None)
    eng._punch_dap_active = False

    loop = asyncio.get_running_loop()
    tail = loop.create_future()
    tail.set_result(True)
    tasks = []
    for i in (1, 2, 3, 4):
        done = loop.create_future()
        # 0x85 is unknown to the predictor -> always forwarded
        tasks.append(asyncio.create_task(eng._process_el_command(
            bytes([0x85, i]), w, tail, done)))
        tail = done
    results = await asyncio.gather(*tasks)
    assert all(results), results
    got = [c[1] for c in w.chunks]
    assert got == [1, 2, 3, 4], f"responses out of order: {got}"
    print("PASS: 4-deep pipeline returns responses strictly in request order")


async def test_pipeline_abort_on_failure():
    """If an earlier command fails, later responses must NOT be written."""
    eng = make_engine()
    w = FakeWriter()

    async def fake_forward(data):
        idx = data[1]
        if idx == 1:
            await asyncio.sleep(0.02)
            return None  # timeout / failure
        return bytes([0x05, idx, 0x01])

    eng._forward_dap_cmd = fake_forward

    loop = asyncio.get_running_loop()
    tail = loop.create_future()
    tail.set_result(True)
    tasks = []
    for i in (1, 2):
        done = loop.create_future()
        tasks.append(asyncio.create_task(eng._process_el_command(
            bytes([0x85, i]), w, tail, done)))
        tail = done
    results = await asyncio.gather(*tasks)
    assert results == [False, False], results
    assert w.chunks == [], f"no bytes should reach Keil after failure: {w.chunks}"
    print("PASS: pipeline aborts cleanly; no out-of-order/garbage bytes on failure")


def test_prediction_safety():
    # Pure-write Transfer is predictable
    pred = dt.BridgeEngine._predict_transfer_response(
        bytes([0x05, 0x00, 0x01, 0x00]) + b"\x11\x22\x33\x44")
    assert pred == bytes([0x05, 0x01, 0x01]), pred
    # Read Transfer is NOT predictable
    pred = dt.BridgeEngine._predict_transfer_response(bytes([0x05, 0x00, 0x01, 0x02]))
    assert pred is None
    # Write TransferBlock predictable, read not
    blk = bytes([0x06, 0x00, 0x01, 0x00, 0x00]) + b"\xAA\xBB\xCC\xDD"
    assert dt.BridgeEngine._predict_transfer_block_response(blk) == bytes([0x06, 0x01, 0x00, 0x01])
    assert dt.BridgeEngine._predict_transfer_block_response(bytes([0x06, 0x00, 0x01, 0x00, 0x02])) is None
    print("PASS: prediction only applies to side-effect-free write commands")


def test_stream_reassembly():
    # One complete Transfer command
    cmd = bytes([0x05, 0x00, 0x01, 0x00]) + b"\x11\x22\x33\x44"
    assert dt.BridgeEngine._dap_command_length(bytearray(cmd)) == len(cmd)
    # Incomplete -> None (wait for more bytes)
    assert dt.BridgeEngine._dap_command_length(bytearray(cmd[:-1])) is None
    # ExecuteCommands wrapping two fixed commands
    batch = bytes([0x7F, 0x02]) + bytes([0x02, 0x01]) + bytes([0x11, 0, 0, 0, 0])
    assert dt.BridgeEngine._dap_command_length(bytearray(batch)) == len(batch)
    print("PASS: TCP stream reassembly finds exact command boundaries")


async def test_poll_prefetch_engages_and_invalidates():
    """3rd+ identical Transfer poll must be answered from prefetch; a
    different command must discard the speculation."""
    eng = make_engine()
    calls = []

    async def fake_forward(data):
        calls.append(bytes(data))
        await asyncio.sleep(0.01)
        return bytes([0x05, 0x01, 0x01, 0xAA])

    eng._forward_dap_cmd = fake_forward
    poll = bytes([0x05, 0x00, 0x01, 0x0F])  # read AP DRW, count=1

    prev = None
    for i in range(4):
        resp = await eng._forward_dap_cmd_spec(poll, prev)
        assert resp is not None
        prev = poll
    # let the in-flight speculative copy land
    await asyncio.sleep(0.05)
    # polls 1,2 direct; prefetch armed after poll2; polls 3,4 consume the
    # prefetch and re-arm => 5 total board sends (1 still in flight)
    assert eng._spec_read_task is not None, "speculation should be armed"
    assert len(calls) == 5, f"expected 5 board sends, got {len(calls)}"

    # a different command discards speculation
    other = bytes([0x05, 0x00, 0x01, 0x02])
    await eng._forward_dap_cmd_spec(other, poll)
    assert eng._spec_read_task is None, "different cmd must discard speculation"
    print("PASS: poll prefetch engages on repeat and invalidates on new command")


async def test_poll_prefetch_latency_hidden():
    """With prefetch, steady-state poll latency must be ~0 instead of RTT."""
    eng = make_engine()
    RTT = 0.05

    async def fake_forward(data):
        await asyncio.sleep(RTT)
        return bytes([0x05, 0x01, 0x01, 0xAA])

    eng._forward_dap_cmd = fake_forward
    poll = bytes([0x05, 0x00, 0x01, 0x0F])

    import time
    prev = None
    for _ in range(2):  # warm up (2 direct round trips)
        await eng._forward_dap_cmd_spec(poll, prev)
        prev = poll
    latencies = []
    for _ in range(5):
        await asyncio.sleep(RTT + 0.01)  # Keil-side processing gap
        t0 = time.monotonic()
        await eng._forward_dap_cmd_spec(poll, poll)
        latencies.append(time.monotonic() - t0)
    avg = sum(latencies) / len(latencies)
    assert avg < RTT / 3, f"prefetch did not hide RTT: avg={avg*1000:.1f}ms"
    print(f"PASS: steady-state poll latency {avg*1000:.1f}ms << RTT {RTT*1000:.0f}ms")


async def test_flash_windowed_upload():
    """Remote flash streams chunks in windows and succeeds end-to-end."""
    eng = make_engine()
    sends = []

    async def fake_relay_send(msg):
        sends.append(bytes(msg))

    eng._relay_send = fake_relay_send
    total = 20 * 1024
    orig = dt.parse_intel_hex
    dt.parse_intel_hex = lambda p: [(0x08000000, bytes(total))]
    try:
        n_chunks = total // 1024
        # START ack + per-chunk acks + final programming OK
        acks = [bytes([dt.FLASH_STATUS_OK])] * (1 + n_chunks)
        acks.append(bytes([dt.FLASH_STATUS_OK]) + b"done")

        async def fake_wait(timeout):
            return acks.pop(0) if acks else None

        eng._wait_flash_resp = fake_wait
        ok = await eng._remote_flash("fake.hex", None)
    finally:
        dt.parse_intel_hex = orig
    assert ok is True
    assert len(sends) == 1 + n_chunks + 1, len(sends)
    assert sends[0][1] == dt.FLASH_CMD_START
    assert all(m[1] == dt.FLASH_CMD_DATA for m in sends[1:-1])
    assert sends[-1][1] == dt.FLASH_CMD_FINISH
    # addresses ascend by 1KB
    import struct as st
    addrs = [st.unpack_from('<I', m, 2)[0] for m in sends[1:-1]]
    assert addrs == [0x08000000 + i * 1024 for i in range(n_chunks)]
    print("PASS: windowed flash upload sends all chunks and reports success")


def test_flash_cli_entry_exists():
    assert callable(dt.flash_cli) and callable(getattr(dt, "FlashControlServer"))
    assert dt.DEFAULT_CTRL_PORT == 3243
    print("PASS: CLI flash entry and control server present")


async def main():
    await test_packet_count_reported_as_pipeline()
    await test_ordered_pipeline_out_of_order_device()
    await test_pipeline_abort_on_failure()
    test_prediction_safety()
    test_stream_reassembly()
    await test_poll_prefetch_engages_and_invalidates()
    await test_poll_prefetch_latency_hidden()
    await test_flash_windowed_upload()
    test_flash_cli_entry_exists()
    print("\nALL TESTS PASSED")


if __name__ == "__main__":
    asyncio.run(main())
    sys.exit(0)
