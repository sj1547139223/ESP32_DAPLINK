#include <windows.h>
#include <cstdio>
using Cap = int (__cdecl *)(unsigned long, void *);
DWORD WINAPI closer(void *) {
    for (int i=0;i<50;++i) {
        Sleep(100);
        HWND w=FindWindowA("EspDapAgdiSettingsWindow", "ESP-DAP Remote Debugger Setup");
        if (w) { PostMessageA(w, WM_COMMAND, IDCANCEL, 0); return 0; }
    }
    return 1;
}
int main() {
    HMODULE d=LoadLibraryA("dist\\EspDapAgdi.dll");
    if(!d) return 1;
    auto cap=reinterpret_cast<Cap>(GetProcAddress(d,"DllUv3Cap"));
    HANDLE t=CreateThread(nullptr,0,closer,nullptr,0,nullptr);
    int r=cap(1,reinterpret_cast<void*>(1));
    WaitForSingleObject(t,6000); CloseHandle(t); FreeLibrary(d);
    std::printf("settings callback result=%d\n",r); return r==1?0:2;
}