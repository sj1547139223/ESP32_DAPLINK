#pragma once

#include <cstdint>

using UC8 = uint8_t;
using U16 = uint16_t;
using U32 = uint32_t;
using I32 = int32_t;
using UL32 = uint32_t;

union GVAL {
    U32 u32;
    I32 i32;
    uint64_t u64;
    int64_t i64;
    float f32;
    double f64;
    UC8 uc8[8];
};

#pragma pack(push, 1)
struct GADR {
    UL32 Adr;
    UL32 ErrAdr;
    UL32 nLen;
    U16 mSpace;
};

struct RgARM {
    U32 cur[16];
    U32 cpsr;
    U32 spsr;
    U32 usr[7];
    U32 fiq[8];
    U32 irq[3];
    U32 svc[3];
    U32 abt[3];
    U32 und[3];
    int64_t nCycles;
};

struct SUPP {
    U32 MemAccR : 1;
    U32 RegAccR : 1;
    U32 hTrace : 1;
    U32 hCover : 1;
    U32 hPaLyze : 1;
    U32 hMemMap : 1;
    U32 ResetR : 1;
    U32 ExtBrk : 1;
    U32 LaSupp : 1;
    U32 ExtBrkSupp : 1;
    U32 ExcTrcSupp : 1;
    U32 DbgRecoverySupp : 1;
    U32 SwBreakConfSupp : 1;
    U32 PowerMeasurement : 1;
    U32 TargetMap : 1;
    U32 ItmTrace : 1;
    U32 DbgUnitTimer : 1;
    U32 TpData : 1;
    U32 TpInstrRunSusp : 1;
    U32 TpInstrHalt : 1;
    U32 reserved : 12;
};

struct OIL {
    I32 Job;
    I32 pos;
    I32 low;
    I32 hig;
    char *label;
    char *ctext;
};

struct FLASHPARM {
    UL32 start;
    UL32 many;
    UC8 *image;
    UL32 ActSize;
    UL32 Stop : 1;
    UL32 Res[16];
};

struct AG_Bps {
    AG_Bps *next;
    AG_Bps *prev;
    UL32 type : 4;
    UL32 enabled : 1;
    UL32 ReCalc : 1;
    UL32 BytObj : 1;
    UL32 Adr;
    UL32 mSpace;
    void *pV;
    UL32 tsize;
    UL32 many;
    U16 acc;
    U16 BitPos;
    UL32 number;
    I32 rcount;
    I32 ocount;
    void *ep;
    char *cmd;
    char *Line;
    char *pF;
    UL32 nLine;
    UC8 Opc[8];
};
#pragma pack(pop)

using AG_BP = AG_Bps;
using pCBF = U32 (*)(U32, void *);

constexpr U16 AG_INITFEATURES = 0x0100;
constexpr U16 AG_GETFEATURE = 0x0200;
constexpr U16 AG_INITITEM = 0x0300;
constexpr U16 AG_EXECITEM = 0x0400;
constexpr U16 AG_F_MEMACCR = 0x01;
constexpr U16 AG_F_REGACCR = 0x02;
constexpr U16 AG_F_TRACE = 0x03;
constexpr U16 AG_F_COVERAGE = 0x04;
constexpr U16 AG_F_PALYZE = 0x05;
constexpr U16 AG_F_MEMMAP = 0x06;
constexpr U16 AG_F_RESETR = 0x07;
constexpr U16 AG_F_EXTBRKSUPP = 0x0E;
constexpr U16 AG_INITBPHEAD = 0x0E;
constexpr U16 AG_INITCURPC = 0x0F;
constexpr U16 AG_INITCALLBACK = 0x12;
constexpr U16 AG_INITFLASHLOAD = 0x13;
constexpr U16 AG_STARTFLASHLOAD = 0x14;
constexpr U16 AG_UNINIT = 0x0C;
constexpr U16 AG_RESET = 0x0D;

constexpr U16 AG_READ = 0x01;
constexpr U16 AG_WRITE = 0x02;
constexpr U16 AG_WROPC = 0x03;
constexpr U16 AG_RDOPC = 0x04;
constexpr U16 AG_F_WRITE = 0x0A;
constexpr U16 AG_F_VERIFY = 0x0B;
constexpr U16 AG_F_ERASE = 0x0C;
constexpr U16 AG_F_RUN = 0x0D;

constexpr U32 AG_CB_PROGRESS = 2;
constexpr U32 AG_CB_EXECCMD = 4;
constexpr U32 AG_CB_FORCEUPDATE = 5;
constexpr U32 AG_CB_MSGSTRING = 8;
constexpr U32 AG_CB_GETFLASHPARAM = 15;
constexpr I32 PROGRESS_INIT = 1;
constexpr I32 PROGRESS_KILL = 2;
constexpr I32 PROGRESS_SETPOS = 3;
constexpr I32 PROGRESS_INITTXT = 4;
constexpr I32 PROGRESS_SETTEXT = 5;

constexpr U16 AG_MEMMAP = 0x01;
constexpr U16 AG_GETMEMATT = 0x02;
constexpr U16 AG_SETMEMATT = 0x03;
constexpr U32 AG_ATR_EXEC = 0x01;
constexpr U32 AG_ATR_READ = 0x02;
constexpr U32 AG_ATR_WRITE = 0x04;
// Cortex AGDI drivers (J-Link, CMSIS-DAP and ST-Link) expose the editor
// execution-break state in the high attribute nibble: 0x0400/0x0800.
constexpr U32 AG_ATR_BREAK = 0x0400;
constexpr U32 AG_ATR_BPDIS = 0x0800;
constexpr U32 AG_ATR_THUMB = 0x80;

constexpr U16 AG_STOPRUN = 0x01;
constexpr U16 AG_NSTEP = 0x02;
constexpr U16 AG_GOTILADR = 0x03;
constexpr U16 AG_GOFORBRK = 0x04;

constexpr U16 AG_BPQUERY = 0x01;
constexpr U16 AG_BPTOGGLE = 0x02;
constexpr U16 AG_BPINSREM = 0x03;
constexpr U16 AG_BPACTIVATE = 0x04;
constexpr U16 AG_BPDISALL = 0x05;
constexpr U16 AG_BPKILLALL = 0x06;
constexpr U16 AG_BPEXQUERY = 0x07;
constexpr U16 AG_BPENABLE = 0x08;
constexpr U16 AG_BPDISABLE = 0x09;
constexpr U16 AG_BPKILL = 0x0A;
constexpr U16 AG_BPSET = 0x0B;
constexpr U16 AG_CANHANDLEBP = 0x0C;

constexpr U16 AG_BF_LINK = 0x01;
constexpr U16 AG_BF_UNLINK = 0x02;
constexpr U16 AG_BF_QUERY = 0x03;
constexpr U16 AG_BF_CHANGE = 0x04;
constexpr U16 AG_BF_ACCEPT = 0x05;
constexpr U16 AG_BF_CLEARATTR = 0x06;
constexpr U16 AG_BF_SETATTR = 0x07;
constexpr U16 AG_BF_GETHEAD = 0x08;
constexpr U16 AG_BF_TARGET = 0x09;

static_assert(sizeof(SUPP) == sizeof(U32), "AGDI SUPP must remain a 32-bit feature word");

