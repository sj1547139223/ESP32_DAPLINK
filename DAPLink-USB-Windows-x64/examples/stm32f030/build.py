from hashlib import shake_256
from pathlib import Path
import subprocess
import zlib


IMAGE_SIZE = 8 * 1024
ROOT = Path(__file__).resolve().parent


def main():
    build_dir = ROOT / "build"
    build_dir.mkdir(exist_ok=True)
    elf = build_dir / "benchmark.elf"
    code = build_dir / "benchmark-code.bin"
    output = build_dir / "benchmark.bin"

    subprocess.run(
        [
            "arm-none-eabi-gcc", "-mcpu=cortex-m0", "-mthumb", "-Os",
            "-ffreestanding", "-ffunction-sections", "-fdata-sections",
            "-nostdlib", "-Wl,--gc-sections", f"-DBENCH_IMAGE_SIZE={IMAGE_SIZE}",
            "-T", str(ROOT / "benchmark.ld"), str(ROOT / "benchmark.c"),
            "-o", str(elf),
        ],
        check=True,
    )
    subprocess.run(["arm-none-eabi-objcopy", "-O", "binary", str(elf), str(code)], check=True)
    image = code.read_bytes()
    if len(image) >= IMAGE_SIZE:
        raise ValueError("Benchmark code does not fit in the 8 KiB test region")

    # Deterministic non-empty payload for comparing full-image write throughput.
    image += shake_256(b"STM32F030 CMSIS-DAP flash benchmark").digest(IMAGE_SIZE - len(image))
    output.write_bytes(image)
    print(f"{output} ({len(image)} bytes), CRC32 {zlib.crc32(image):08X}")


if __name__ == "__main__":
    main()
