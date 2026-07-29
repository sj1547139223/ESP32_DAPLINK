#include "flash_rpc_transport.h"
#include <winsock2.h>
#include <windows.h>
#include <array>
#include <atomic>
#include <cstdio>
#include <vector>
static bool recv_all(SOCKET s,void*p,int n){char*c=(char*)p;while(n){int r=recv(s,c,n,0);if(r<=0)return false;c+=r;n-=r;}return true;}
static bool send_all(SOCKET s,const void*p,int n){const char*c=(const char*)p;while(n){int r=send(s,c,n,0);if(r<=0)return false;c+=r;n-=r;}return true;}
static void p32(std::vector<unsigned char>&v,unsigned x){v.push_back(x);v.push_back(x>>8);v.push_back(x>>16);v.push_back(x>>24);}
static void frame(SOCKET s,const std::vector<unsigned char>&v){unsigned char h[2]={(unsigned char)(v.size()>>8),(unsigned char)v.size()};send_all(s,h,2);send_all(s,v.data(),(int)v.size());}
struct State { std::atomic<int> ready{0}; unsigned short port=0; unsigned char ack[2]{9,9}; };
static DWORD WINAPI server(void*arg){auto&st=*(State*)arg;SOCKET l=socket(AF_INET,SOCK_STREAM,IPPROTO_TCP);sockaddr_in a{};a.sin_family=AF_INET;a.sin_addr.s_addr=htonl(INADDR_LOOPBACK);a.sin_port=0;bind(l,(sockaddr*)&a,sizeof(a));listen(l,1);int z=sizeof(a);getsockname(l,(sockaddr*)&a,&z);st.port=ntohs(a.sin_port);st.ready=1;SOCKET c=accept(l,nullptr,nullptr);unsigned char h[2];recv_all(c,h,2);int n=(h[0]<<8)|h[1];std::vector<unsigned char> req(n);recv_all(c,req.data(),n);unsigned seq=req[0]|req[1]<<8|req[2]<<16|req[3]<<24;
 for(int i=0;i<2;++i){std::vector<unsigned char> v;p32(v,seq);v.push_back(0x47);v.push_back(0);p32(v,2);p32(v,0x1000+i*256);p32(v,(i+1)*256);p32(v,512);frame(c,v);recv_all(c,&st.ack[i],1);}std::vector<unsigned char> e;p32(e,seq);e.push_back(0x42);e.push_back(11);const char*m="cancelled";e.insert(e.end(),m,m+9);frame(c,e);closesocket(c);closesocket(l);return 0;}
static bool progress(unsigned,unsigned,unsigned,unsigned,void*p){int&count=*(int*)p;return ++count<2;}
int main(){WSADATA w{};WSAStartup(MAKEWORD(2,2),&w);State st;HANDLE t=CreateThread(nullptr,0,server,&st,0,nullptr);while(!st.ready)Sleep(1);esp_dap::FlashRpcTransport tr;if(!tr.open("127.0.0.1",st.port))return 1;int count=0;tr.set_progress_callback(progress,&count);std::array<unsigned char,32> sha{};esp_dap::FlashResult out{};bool ok=tr.end(1,0,sha,out);WaitForSingleObject(t,3000);CloseHandle(t);WSACleanup();if(ok||count!=2||st.ack[0]!=0||st.ack[1]!=1){std::printf("FAIL ok=%d count=%d ack=%u,%u\n",ok,count,st.ack[0],st.ack[1]);return 2;}std::puts("PASS: FLASH_PROGRESS + cancel acknowledgement");return 0;}
