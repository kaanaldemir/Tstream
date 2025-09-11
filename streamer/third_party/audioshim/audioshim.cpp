// ======= preprocessor + includes (order matters!) =======
#define _WIN32_WINNT 0x0A00   // Win10/11 APIs
#define WIN32_LEAN_AND_MEAN
#define NOMINMAX

// Winsock2 MUST come before windows.h to avoid conflicts with winsock.h
#include <winsock2.h>
#include <ws2tcpip.h>

#include <windows.h>
#include <mmdeviceapi.h>
#include <audioclient.h>
#include <audiopolicy.h>
#include <functiondiscoverykeys_devpkey.h>
#include <initguid.h>
#include <audioclientactivationparams.h> // PROCESS LOOPBACK params
#include <combaseapi.h>
#include <avrt.h>
#include <tlhelp32.h>

#include <string>
#include <vector>
#include <cstdio>
#include <cstdint>
#include <thread>

// TCP target (must match Go: 127.0.0.1:49200)
static const char* kHost = "127.0.0.1";
static const int   kPort = 49200;

// Find PID of a process by name (e.g., "Discord.exe")
DWORD FindProcessIdByName(const wchar_t* exeName) {
    DWORD pid = 0;
    HANDLE snap = CreateToolhelp32Snapshot(TH32CS_SNAPPROCESS, 0);
    if (snap == INVALID_HANDLE_VALUE) return 0;
    PROCESSENTRY32W pe = { sizeof(pe) };
    if (Process32FirstW(snap, &pe)) {
        do {
            if (_wcsicmp(pe.szExeFile, exeName) == 0) {
                pid = pe.th32ProcessID;
                break;
            }
        } while (Process32NextW(snap, &pe));
    }
    CloseHandle(snap);
    return pid;
}

// Simple blocking TCP connect -> returns SOCKET or INVALID_SOCKET
SOCKET ConnectPCM() {
    WSADATA w;
    if (WSAStartup(MAKEWORD(2, 2), &w) != 0) return INVALID_SOCKET;

    SOCKET s = socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (s == INVALID_SOCKET) return INVALID_SOCKET;

    sockaddr_in addr = {};
    addr.sin_family = AF_INET;
    addr.sin_port = htons((u_short)kPort);
    inet_pton(AF_INET, kHost, &addr.sin_addr);
    if (connect(s, (sockaddr*)&addr, sizeof(addr)) == SOCKET_ERROR) {
        closesocket(s);
        return INVALID_SOCKET;
    }
    return s;
}

// Helper to write all bytes
bool SendAll(SOCKET s, const uint8_t* p, size_t n) {
    const uint8_t* cur = p;
    size_t left = n;
    while (left) {
        int sent = send(s, (const char*)cur, (int)left, 0);
        if (sent <= 0) return false;
        cur += sent; left -= sent;
    }
    return true;
}

// Minimal RAII
struct CoInit { CoInit(){ CoInitializeEx(nullptr, COINIT_MULTITHREADED); } ~CoInit(){ CoUninitialize(); } };

int wmain(int argc, wchar_t** argv) {
    // Optional args: -exclude <ProcessName.exe>  -tcp <ip:port>
    const wchar_t* excludeExe = L"Discord.exe";
    for (int i=1; i<argc; ++i) {
        if (_wcsicmp(argv[i], L"-exclude") == 0 && i+1<argc) excludeExe = argv[++i];
    }

    DWORD excludePid = FindProcessIdByName(excludeExe);
    // Proceed even if 0 (means no Discord running -> nothing to exclude)
    wprintf(L"audioshim: excluding process tree: %s (pid=%lu)\n", excludeExe, excludePid);

    // Establish TCP first (FFmpeg waits on it)
    SOCKET sock = ConnectPCM();
    if (sock == INVALID_SOCKET) {
        fprintf(stderr, "audioshim: TCP connect failed to %s:%d\n", kHost, kPort);
        return 2;
    }

    CoInit com;
    HRESULT hr;

    // Default render endpoint
    IMMDeviceEnumerator* enumr = nullptr;
    hr = CoCreateInstance(__uuidof(MMDeviceEnumerator), nullptr, CLSCTX_ALL,
                          __uuidof(IMMDeviceEnumerator), (void**)&enumr);
    if (FAILED(hr)) { fprintf(stderr, "MMDeviceEnumerator failed: 0x%lx\n", hr); return 3; }

    IMMDevice* device = nullptr;
    hr = enumr->GetDefaultAudioEndpoint(eRender, eConsole, &device);
    enumr->Release();
    if (FAILED(hr)) { fprintf(stderr, "GetDefaultAudioEndpoint failed: 0x%lx\n", hr); return 3; }

    // Activate with PROCESS LOOPBACK (exclude target process tree)
    IAudioClient* audio = nullptr;

    AUDIOCLIENT_ACTIVATION_PARAMS act = {};
    act.ActivationType = AUDIOCLIENT_ACTIVATION_TYPE_PROCESS_LOOPBACK;
    AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS loop = {};
    loop.TargetProcessId = excludePid; // 0 -> no special target
    loop.ProcessLoopbackMode = PROCESS_LOOPBACK_MODE_EXCLUDE_TARGET_PROCESS_TREE;

    act.ActivationType = AUDIOCLIENT_ACTIVATION_TYPE_PROCESS_LOOPBACK;
    act.ProcessLoopbackParams = loop;

    PROPVARIANT pv = {};
    pv.vt = VT_BLOB;
    pv.blob.cbSize = sizeof(AUDIOCLIENT_ACTIVATION_PARAMS);
    pv.blob.pBlobData = (BYTE*)&act;

    hr = device->Activate(__uuidof(IAudioClient), CLSCTX_ALL, &pv, (void**)&audio);
    PropVariantClear(&pv);
    if (FAILED(hr)) {
        fprintf(stderr, "Activate (process loopback) failed: 0x%lx\n", hr);
        device->Release();
        return 4;
    }

    WAVEFORMATEX* mix = nullptr;
    hr = audio->GetMixFormat(&mix);
    if (FAILED(hr)) { fprintf(stderr, "GetMixFormat failed: 0x%lx\n", hr); audio->Release(); device->Release(); return 5; }

    // Force 48k stereo S16LE if possible
    WAVEFORMATEXTENSIBLE want = {};
    want.Format.wFormatTag = WAVE_FORMAT_EXTENSIBLE;
    want.Format.nChannels = 2;
    want.Format.nSamplesPerSec = 48000;
    want.Format.wBitsPerSample = 16;
    want.Format.nBlockAlign = (want.Format.nChannels * want.Format.wBitsPerSample) / 8;
    want.Format.nAvgBytesPerSec = want.Format.nSamplesPerSec * want.Format.nBlockAlign;
    want.Format.cbSize = 22;
    want.Samples.wValidBitsPerSample = 16;
    want.dwChannelMask = SPEAKER_FRONT_LEFT | SPEAKER_FRONT_RIGHT;
    want.SubFormat = KSDATAFORMAT_SUBTYPE_PCM;

    // Loopback shared mode
    REFERENCE_TIME bufferDur = 10000000 / 50; // ~20ms
    hr = audio->Initialize(AUDCLNT_SHAREMODE_SHARED,
                           AUDCLNT_STREAMFLAGS_LOOPBACK,
                           bufferDur, 0, (WAVEFORMATEX*)&want, nullptr);
    if (FAILED(hr)) {
        // fallback to mix format
        hr = audio->Initialize(AUDCLNT_SHAREMODE_SHARED,
                               AUDCLNT_STREAMFLAGS_LOOPBACK,
                               bufferDur, 0, mix, nullptr);
        if (FAILED(hr)) { fprintf(stderr, "IAudioClient Initialize failed: 0x%lx\n", hr); CoTaskMemFree(mix); audio->Release(); device->Release(); return 6; }
    }

    UINT32 bufferFrames = 0;
    audio->GetBufferSize(&bufferFrames);

    IAudioCaptureClient* cap = nullptr;
    hr = audio->GetService(__uuidof(IAudioCaptureClient), (void**)&cap);
    if (FAILED(hr)) { fprintf(stderr, "GetService(IAudioCaptureClient) failed: 0x%lx\n", hr); CoTaskMemFree(mix); audio->Release(); device->Release(); return 7; }

    HANDLE hTask = AvSetMmThreadCharacteristicsW(L"Pro Audio", NULL);
    audio->Start();

    WAVEFORMATEX fmt = want.Format;
    bool useMix = false;
    if (FAILED(hr)) { }
    // If initialized with mix, pull mix format (simplify: trust 48k/2ch/16 or convert externally with FFmpeg if needed)
    // For MVP, stream raw bytes regardless; FFmpeg can resample if required via -ar/-ac.

    UINT32 pkt = 0;
    while (true) {
        Sleep(5);
        UINT32 frames = 0;
        DWORD flags = 0;
        BYTE* data = nullptr;
        hr = cap->GetBuffer(&data, &frames, &flags, NULL, NULL);
        if (hr == AUDCLNT_S_BUFFER_EMPTY) continue;
        if (FAILED(hr)) break;

        size_t bytes = frames * fmt.nBlockAlign;
        if (bytes && data) {
            if (!SendAll(sock, data, bytes)) break;
        }
        cap->ReleaseBuffer(frames);
        pkt++;
    }

    audio->Stop();
    if (hTask) AvRevertMmThreadCharacteristics(hTask);
    cap->Release();
    CoTaskMemFree(mix);
    audio->Release();
    device->Release();
    closesocket(sock);
    WSACleanup();
    return 0;
}
