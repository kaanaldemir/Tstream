// AudioShim: WASAPI Process-Loopback capture to named pipe (PCM s16le 48k stereo)
// Excludes one or more processes by name (e.g., "Discord.exe").
// Usage:
//   audioshim.exe --pipe \\.\pipe\audioshim --rate 48000 --channels 2 --exclude Discord.exe --exclude AnotherApp.exe
//
// Notes:
// - Uses ActivateAudioInterfaceAsync + AUDIOCLIENT_ACTIVATION_PARAMS to request
//   PROCESS_LOOPBACK_MODE_EXCLUDE_TARGET_PROCESS_TREE for each excluded process.
//   If that fails (older Windows), falls back to system-wide loopback capture.
// - Writes raw PCM s16le interleaved to the named pipe, blocking until reader connects.
// - Minimal error handling; logs to stderr.

#include <windows.h>
#include <mmdeviceapi.h>
#include <audioclient.h>
#include <functiondiscoverykeys_devpkey.h>
#include <avrt.h>
#include <comdef.h>
#include <stdio.h>
#include <string>
#include <vector>
#include <algorithm>
#include <memory>
#include <thread>
#include <atomic>

#pragma comment(lib, "ole32.lib")
#pragma comment(lib, "oleaut32.lib")
#pragma comment(lib, "mmdevapi.lib")
#pragma comment(lib, "avrt.lib")

// --- Helpers ---
static void logf(const wchar_t* fmt, ...) {
    va_list ap; va_start(ap, fmt);
    wchar_t buf[1024]; _vsnwprintf_s(buf, _TRUNCATE, fmt, ap);
    va_end(ap);
    fwprintf(stderr, L"%s\n", buf);
}

static bool iequals(const std::wstring& a, const std::wstring& b) {
    if (a.size() != b.size()) return false;
    for (size_t i=0;i<a.size();++i) if (towlower(a[i]) != towlower(b[i])) return false;
    return true;
}

// --- args ---
struct Args {
    std::wstring pipe = L"\\\\.\\pipe\\audioshim";
    UINT32 rate = 48000;
    WORD channels = 2;
    std::vector<std::wstring> excludes{L"Discord.exe"}; // default critical
};

static Args parseArgs(int argc, wchar_t** argv) {
    Args a;
    for (int i=1;i<argc;i++) {
        std::wstring s = argv[i];
        auto next = [&]() -> std::wstring {
            if (i+1 < argc) return argv[++i];
            return L"";
        };
        if (s==L"--pipe") a.pipe = next();
        else if (s==L"--rate") a.rate = (UINT32)_wtoi(next().c_str());
        else if (s==L"--channels") a.channels = (WORD)_wtoi(next().c_str());
        else if (s==L"--exclude") a.excludes.push_back(next());
    }
    // ensure at least Discord.exe
    bool hasDiscord=false;
    for (auto &e: a.excludes) if (iequals(e, L"Discord.exe") || iequals(e, L"Discord")) hasDiscord=true;
    if (!hasDiscord) a.excludes.push_back(L"Discord.exe");
    return a;
}

// --- Pipe ---
static HANDLE makePipeServer(const std::wstring& path) {
    HANDLE h = CreateNamedPipeW(
        path.c_str(),
        PIPE_ACCESS_OUTBOUND | FILE_FLAG_FIRST_PIPE_INSTANCE,
        PIPE_TYPE_BYTE | PIPE_READMODE_BYTE | PIPE_WAIT,
        1, 1<<20, 1<<20, 0, nullptr);
    if (h==INVALID_HANDLE_VALUE) {
        logf(L"CreateNamedPipe failed: %lu", GetLastError());
        return INVALID_HANDLE_VALUE;
    }
    logf(L"[audioshim] waiting for reader on %s", path.c_str());
    BOOL ok = ConnectNamedPipe(h, nullptr) ? TRUE :
              (GetLastError()==ERROR_PIPE_CONNECTED);
    if (!ok) {
        logf(L"ConnectNamedPipe failed: %lu", GetLastError());
        CloseHandle(h); return INVALID_HANDLE_VALUE;
    }
    logf(L"[audioshim] reader connected");
    return h;
}

// --- Process lookup (find PID by name) ---
#include <tlhelp32.h>
static std::vector<DWORD> findPidsByImage(const std::wstring& image) {
    std::vector<DWORD> pids;
    HANDLE snap = CreateToolhelp32Snapshot(TH32CS_SNAPPROCESS, 0);
    if (snap==INVALID_HANDLE_VALUE) return pids;
    PROCESSENTRY32W pe{sizeof(pe)};
    if (Process32FirstW(snap, &pe)) {
        do {
            if (iequals(pe.szExeFile, image)) pids.push_back(pe.th32ProcessID);
        } while (Process32NextW(snap, &pe));
    }
    CloseHandle(snap);
    return pids;
}

// --- COM smart releaser ---
template<typename T> struct com_ptr {
    T* p=nullptr;
    ~com_ptr(){ if(p) p->Release(); }
    T** operator&(){ return &p; }
    T* operator->() const { return p; }
    operator bool() const { return p!=nullptr; }
};

// --- ActivateAudioInterfaceAsync plumbing (sync wait) ---
#include <initguid.h>
#include <audioclientactivationparams.h> // Windows 10+ SDK

class ActivateCb : public IActivateAudioInterfaceCompletionHandler {
    LONG ref_ = 1;
public:
    HANDLE done=CreateEventW(nullptr, TRUE, FALSE, nullptr);
    HRESULT hr=S_OK;
    com_ptr<IUnknown> result;

    ULONG STDMETHODCALLTYPE AddRef() override { return InterlockedIncrement(&ref_); }
    ULONG STDMETHODCALLTYPE Release() override {
        LONG c = InterlockedDecrement(&ref_);
        if (!c) delete this;
        return c;
    }
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, VOID **ppv) override {
        if (riid==__uuidof(IUnknown) || riid==__uuidof(IActivateAudioInterfaceCompletionHandler)) {
            *ppv=this; AddRef(); return S_OK;
        }
        *ppv=nullptr; return E_NOINTERFACE;
    }
    HRESULT STDMETHODCALLTYPE ActivateCompleted(IActivateAudioInterfaceAsyncOperation *op) override {
        hr = op->GetActivateResult(&hr, &result.p);
        SetEvent(done);
        return S_OK;
    }
};

// Try process-loopback with EXCLUDE target process. If succeed -> returns IAudioClient*.
// If not supported or fails, returns null (caller will fallback to system loopback).
static IAudioClient* activateProcessLoopbackExclude(DWORD excludePid) {
    com_ptr<IActivateAudioInterfaceAsyncOperation> op;
    auto cb = new ActivateCb();

    // Build activation params
    AUDIOCLIENT_ACTIVATION_PARAMS ap{};
    ap.ActivationType = AUDIOCLIENT_ACTIVATION_TYPE_PROCESS_LOOPBACK;
    ap.ProcessLoopbackParams.TargetProcessId = excludePid;
    ap.ProcessLoopbackParams.ProcessLoopbackMode = PROCESS_LOOPBACK_MODE_EXCLUDE_TARGET_PROCESS_TREE;

    PROPVARIANT pv; PropVariantInit(&pv);
    pv.vt = VT_BLOB;
    pv.blob.cbSize = sizeof(ap);
    pv.blob.pBlobData = (BYTE*)&ap;

    HRESULT hr = ActivateAudioInterfaceAsync(
        VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK,
        __uuidof(IAudioClient),
        &pv,
        cb,
        &op.p);
    if (FAILED(hr)) {
        logf(L"ActivateAudioInterfaceAsync failed (0x%08X)", hr);
        return nullptr;
    }

    WaitForSingleObject(cb->done, 5000);
    if (FAILED(cb->hr) || !cb->result) {
        logf(L"Activate result failed (0x%08X)", cb->hr);
        return nullptr;
    }

    IAudioClient* client=nullptr;
    cb->result->QueryInterface(__uuidof(IAudioClient), (void**)&client);
    return client; // may be null
}

// System-wide loopback (fallback)
static IAudioClient* activateSystemLoopback() {
    com_ptr<IMMDeviceEnumerator> en;
    if (FAILED(CoCreateInstance(__uuidof(MMDeviceEnumerator), nullptr, CLSCTX_ALL, IID_PPV_ARGS(&en.p)))) {
        logf(L"MMDeviceEnumerator failed"); return nullptr;
    }
    com_ptr<IMMDevice> dev;
    if (FAILED(en->GetDefaultAudioEndpoint(eRender, eConsole, &dev.p))) {
        logf(L"GetDefaultAudioEndpoint failed"); return nullptr;
    }
    IAudioClient* client=nullptr;
    if (FAILED(dev->Activate(__uuidof(IAudioClient), CLSCTX_ALL, nullptr, (void**)&client))) {
        logf(L"IMMDevice::Activate IAudioClient failed"); return nullptr;
    }
    return client;
}

// Convert float32 [-1,1] to int16
static void f32_to_s16(const float* in, short* out, size_t n) {
    for (size_t i=0;i<n;i++) {
        float x = in[i];
        if (x< -1.f) x=-1.f; if (x>1.f) x=1.f;
        out[i] = (short)(x * 32767.0f);
    }
}

int wmain(int argc, wchar_t** argv) {
    Args args = parseArgs(argc, argv);

    HRESULT hr = CoInitializeEx(nullptr, COINIT_MULTITHREADED);
    if (FAILED(hr)) { logf(L"COM init failed: 0x%08X", hr); return 1; }

    HANDLE pipe = makePipeServer(args.pipe);
    if (pipe==INVALID_HANDLE_VALUE) return 2;

    // Build exclusion list of PIDs (Discord etc). Use first found; Windows API only takes one target.
    DWORD targetPid = 0;
    for (auto& name : args.excludes) {
        auto pids = findPidsByImage(name);
        if (!pids.empty()) { targetPid = pids[0]; break; }
    }

    com_ptr<IAudioClient> client;
    if (targetPid) {
        client.p = activateProcessLoopbackExclude(targetPid);
        if (client) logf(L"[audioshim] Process-loopback EXCLUDE pid=%lu", targetPid);
    }
    if (!client) {
        client.p = activateSystemLoopback();
        logf(L"[audioshim] Fallback to system loopback (cannot exclude specific process)");
    }
    if (!client) { CloseHandle(pipe); CoUninitialize(); return 3; }

    // choose format
    WAVEFORMATEX req{};
    req.wFormatTag = WAVE_FORMAT_PCM;
    req.nChannels = args.channels;
    req.nSamplesPerSec = args.rate;
    req.wBitsPerSample = 16;
    req.nBlockAlign = (req.nChannels * req.wBitsPerSample)/8;
    req.nAvgBytesPerSec = req.nSamplesPerSec * req.nBlockAlign;

    WAVEFORMATEX* closest=nullptr;
    hr = client->IsFormatSupported(AUDCLNT_SHAREMODE_SHARED, &req, &closest);
    const WAVEFORMATEX* fmt = nullptr;
    bool needConvertF32=false;

    if (hr==S_OK) {
        fmt = &req;
    } else {
        // try float32 shared (typical)
        WAVEFORMATEXTENSIBLE f32{};
        f32.Format.wFormatTag = WAVE_FORMAT_EXTENSIBLE;
        f32.Format.nChannels = args.channels;
        f32.Format.nSamplesPerSec = args.rate;
        f32.Format.wBitsPerSample = 32;
        f32.Format.nBlockAlign = (f32.Format.nChannels * f32.Format.wBitsPerSample)/8;
        f32.Format.nAvgBytesPerSec = f32.Format.nSamplesPerSec * f32.Format.nBlockAlign;
        f32.Samples.wValidBitsPerSample = 32;
        f32.dwChannelMask = (args.channels==2)? (SPEAKER_FRONT_LEFT|SPEAKER_FRONT_RIGHT) : 0;
        f32.SubFormat = KSDATAFORMAT_SUBTYPE_IEEE_FLOAT;

        hr = client->IsFormatSupported(AUDCLNT_SHAREMODE_SHARED, &f32.Format, &closest);
        if (hr==S_OK) {
            fmt = &f32.Format; needConvertF32=true;
        } else if (closest) {
            fmt = closest; // hope it's float32 stereo 48k
            if (fmt->wFormatTag==WAVE_FORMAT_EXTENSIBLE) {
                auto ext = reinterpret_cast<const WAVEFORMATEXTENSIBLE*>(fmt);
                if (ext->SubFormat==KSDATAFORMAT_SUBTYPE_IEEE_FLOAT) needConvertF32=true;
            }
        } else {
            logf(L"Unsupported audio format"); CloseHandle(pipe); CoUninitialize(); return 4;
        }
    }

    // initialize for loopback
    REFERENCE_TIME dur = 10000000; // 1s buffer
    hr = client->Initialize(AUDCLNT_SHAREMODE_SHARED,
        AUDCLNT_STREAMFLAGS_LOOPBACK, dur, 0, fmt, nullptr);
    if (FAILED(hr)) { logf(L"IAudioClient::Initialize failed 0x%08X", hr); CloseHandle(pipe); CoUninitialize(); return 5; }

    com_ptr<IAudioCaptureClient> cap;
    if (FAILED(client->GetService(__uuidof(IAudioCaptureClient), (void**)&cap.p))) {
        logf(L"GetService(IID_IAudioCaptureClient) failed");
        CloseHandle(pipe); CoUninitialize(); return 6;
    }

    // set MMCSS
    DWORD taskIndex=0;
    HANDLE hTask = AvSetMmThreadCharacteristicsW(L"Pro Audio", &taskIndex);

    client->Start();
    logf(L"[audioshim] capturing...");

    const size_t maxFrames = 48000; // chunk
    std::vector<BYTE> bufOut(maxFrames * args.channels * 2);

    for (;;) {
        UINT32 frames=0;
        DWORD flags=0;
        BYTE* data=nullptr;

        hr = cap->GetNextPacketSize(&frames);
        if (FAILED(hr)) break;
        if (!frames) { Sleep(2); continue; }

        hr = cap->GetBuffer(&data, &frames, &flags, nullptr, nullptr);
        if (FAILED(hr)) break;

        if (needConvertF32) {
            // convert float32 -> s16le
            size_t samples = frames * args.channels;
            std::vector<short> tmp(samples);
            f32_to_s16(reinterpret_cast<const float*>(data), tmp.data(), samples);
            DWORD bytes = (DWORD)(samples * sizeof(short));
            DWORD wrote=0;
            WriteFile(pipe, tmp.data(), bytes, &wrote, nullptr);
        } else {
            DWORD bytes = frames * args.channels * 2;
            DWORD wrote=0;
            WriteFile(pipe, data, bytes, &wrote, nullptr);
        }

        cap->ReleaseBuffer(frames);
        if (flags & AUDCLNT_BUFFERFLAGS_SILENT) {
            // still write silence? we'll already wrote samples; ok.
        }
    }

    client->Stop();
    if (hTask) AvRevertMmThreadCharacteristics(hTask);
    if (pipe) { FlushFileBuffers(pipe); DisconnectNamedPipe(pipe); CloseHandle(pipe); }
    if (closest) CoTaskMemFree(closest);
    CoUninitialize();
    logf(L"[audioshim] done");
    return 0;
}
