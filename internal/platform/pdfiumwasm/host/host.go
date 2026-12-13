// Package host provides the shared wazero WASI/Emscripten host environment,
// compilation cache directory selection, error formatting, and WASM memory
// helpers for in-process PDFium WebAssembly runtimes.
//
// It lives in a subpackage of internal/platform/pdfiumwasm rather than the root
// package so callers that only serve the embedded pdfium.wasm bytes (such as
// transport/httpapi) do not pull wazero into their dependency closure.
package host

import (
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/tetratelabs/wazero"
	wazeroapi "github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/emscripten"
)

// EnvCacheDir overrides the on-disk wazero compilation cache directory for PDFium.
const EnvCacheDir = "ARMARI_PDFIUM_CACHE_DIR"

const (
	wasiErrnoSuccess = 0
	wasiErrnoBadf    = 8
	wasiErrnoNosys   = 52

	emscriptenENOSYS = 52
)

// CacheDir resolves and creates (mode 0700) the on-disk wazero compilation cache
// directory for PDFium. Under go test it isolates cache files inside os.TempDir().
// If the directory cannot be created, it returns "" so callers fall back to an
// in-memory compilation cache.
func CacheDir() string {
	var dir string
	if v := strings.TrimSpace(os.Getenv(EnvCacheDir)); v != "" {
		dir = v
	} else if flag.Lookup("test.v") != nil || strings.HasSuffix(os.Args[0], ".test") || strings.HasSuffix(os.Args[0], ".test.exe") {
		dir = filepath.Join(os.TempDir(), "armari-test-pdfium-cache")
	} else if base, err := os.UserCacheDir(); err == nil && base != "" {
		dir = filepath.Join(base, "armari", "pdfium-wazero")
	} else {
		dir = filepath.Join(os.TempDir(), "armari-pdfium-wazero")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	return dir
}

// InstantiateWASIStubs installs minimal sandboxed wasi_snapshot_preview1 stubs
// required by the PDFium Emscripten WASM module (no filesystem or env access).
func InstantiateWASIStubs(ctx context.Context, rt wazero.Runtime) error {
	b := rt.NewHostModuleBuilder("wasi_snapshot_preview1")

	b.NewFunctionBuilder().WithFunc(func(_ context.Context, fd int32) int32 {
		if fd <= 2 {
			return wasiErrnoSuccess
		}
		return wasiErrnoBadf
	}).Export("fd_close")

	b.NewFunctionBuilder().WithFunc(func(_ context.Context, _ int32, _, _, _ uint32) int32 {
		return wasiErrnoBadf
	}).Export("fd_read")

	b.NewFunctionBuilder().WithFunc(func(_ context.Context, _ int32, _, _ uint32, _ int32, _ uint32) int32 {
		return wasiErrnoBadf
	}).Export("fd_seek")

	b.NewFunctionBuilder().WithFunc(func(_ context.Context, m wazeroapi.Module, fd int32, iovs, iovsLen, nwrittenPtr uint32) int32 {
		if fd == 1 || fd == 2 {
			mem := m.Memory()
			var total uint32
			for i := uint32(0); i < iovsLen; i++ {
				if bufLen, ok := mem.ReadUint32Le(iovs + i*8 + 4); ok {
					total += bufLen
				}
			}
			mem.WriteUint32Le(nwrittenPtr, total)
			return wasiErrnoSuccess
		}
		return wasiErrnoBadf
	}).Export("fd_write")

	b.NewFunctionBuilder().WithFunc(func(_ context.Context, _ int32) int32 {
		return wasiErrnoNosys
	}).Export("fd_sync")

	b.NewFunctionBuilder().WithFunc(func(_ context.Context, m wazeroapi.Module, countPtr, bufSizePtr uint32) int32 {
		mem := m.Memory()
		mem.WriteUint32Le(countPtr, 0)
		mem.WriteUint32Le(bufSizePtr, 0)
		return wasiErrnoSuccess
	}).Export("environ_sizes_get")

	b.NewFunctionBuilder().WithFunc(func(_ context.Context, _, _ uint32) int32 {
		return wasiErrnoSuccess
	}).Export("environ_get")

	_, err := b.Instantiate(ctx)
	return err
}

// InstantiateEmscriptenEnvHost installs the "env" host module expected by the
// compiled PDFium Emscripten WASM binary. When maxMemoryBytes > 0, heap growth
// requests exceeding that byte limit are rejected cleanly.
func InstantiateEmscriptenEnvHost(ctx context.Context, rt wazero.Runtime, compiled wazero.CompiledModule, maxMemoryBytes uint64) error {
	env := rt.NewHostModuleBuilder("env")
	exporter, err := emscripten.NewFunctionExporterForModule(compiled)
	if err != nil {
		return err
	}
	exporter.ExportFunctions(env)

	env.NewFunctionBuilder().WithFunc(func(_ context.Context, m wazeroapi.Module, dest, src, num uint32) {
		if num == 0 {
			return
		}
		mem := m.Memory()
		s, ok1 := mem.Read(src, num)
		d, ok2 := mem.Read(dest, num)
		if ok1 && ok2 {
			copy(d, s)
		}
	}).Export("_emscripten_memcpy_js")

	env.NewFunctionBuilder().WithFunc(func(_ context.Context, m wazeroapi.Module, requested uint32) int32 {
		mem := m.Memory()
		cur := mem.Size()
		if requested <= cur {
			return 1
		}
		if maxMemoryBytes > 0 && uint64(requested) > maxMemoryBytes {
			return 0
		}
		needPages := (requested - cur + 65535) / 65536
		if needPages == 0 {
			needPages = 1
		}
		if maxMemoryBytes > 0 && uint64(cur)+uint64(needPages)*65536 > maxMemoryBytes {
			return 0
		}
		if _, ok := mem.Grow(needPages); !ok {
			return 0
		}
		return 1
	}).Export("emscripten_resize_heap")

	env.NewFunctionBuilder().WithFunc(func(_ context.Context) float64 {
		return float64(time.Now().UnixMilli())
	}).Export("emscripten_date_now")

	env.NewFunctionBuilder().WithFunc(func(_ context.Context, m wazeroapi.Module, tzPtr, daylightPtr, stdNamePtr, dstNamePtr uint32) {
		mem := m.Memory()
		mem.WriteUint32Le(tzPtr, 0)
		mem.WriteUint32Le(daylightPtr, 0)
		if stdNamePtr != 0 {
			mem.Write(stdNamePtr, []byte("UTC\x00"))
		}
		if dstNamePtr != 0 {
			mem.Write(dstNamePtr, []byte("UTC\x00"))
		}
	}).Export("_tzset_js")

	writeTM := func(mem wazeroapi.Memory, t time.Time, tmPtr uint32) {
		mem.WriteUint32Le(tmPtr+0, uint32(t.Second()))
		mem.WriteUint32Le(tmPtr+4, uint32(t.Minute()))
		mem.WriteUint32Le(tmPtr+8, uint32(t.Hour()))
		mem.WriteUint32Le(tmPtr+12, uint32(t.Day()))
		mem.WriteUint32Le(tmPtr+16, uint32(t.Month()-1))
		mem.WriteUint32Le(tmPtr+20, uint32(t.Year()-1900))
		mem.WriteUint32Le(tmPtr+24, uint32(t.Weekday()))
		mem.WriteUint32Le(tmPtr+28, uint32(t.YearDay()-1))
		mem.WriteUint32Le(tmPtr+32, 0)
		mem.WriteUint32Le(tmPtr+36, 0)
	}

	env.NewFunctionBuilder().WithFunc(func(_ context.Context, m wazeroapi.Module, lo, hi, tmPtr uint32) {
		sec := int64(uint64(lo) | (uint64(hi) << 32))
		writeTM(m.Memory(), time.Unix(sec, 0).UTC(), tmPtr)
	}).Export("_localtime_js")

	env.NewFunctionBuilder().WithFunc(func(_ context.Context, m wazeroapi.Module, lo, hi, tmPtr uint32) {
		sec := int64(uint64(lo) | (uint64(hi) << 32))
		writeTM(m.Memory(), time.Unix(sec, 0).UTC(), tmPtr)
	}).Export("_gmtime_js")

	// Never panic from WASM host callbacks: close the module cleanly so wazero
	// surfaces a sys.ExitError to the Go caller.
	env.NewFunctionBuilder().WithFunc(func(callCtx context.Context, m wazeroapi.Module) {
		_ = m.CloseWithExitCode(callCtx, 1)
	}).Export("_abort_js")

	env.NewFunctionBuilder().WithFunc(func(callCtx context.Context, m wazeroapi.Module, _, _, _, _ uint32) {
		_ = m.CloseWithExitCode(callCtx, 2)
	}).Export("__assert_fail")

	// Unused POSIX filesystem syscalls (documents load via FPDF_LoadCustomDocument).
	env.NewFunctionBuilder().WithFunc(func(_ context.Context, _ int32, _ uint32, _, _ int32) int32 { return -emscriptenENOSYS }).Export("__syscall_openat")
	env.NewFunctionBuilder().WithFunc(func(_ context.Context, _ int32, _ uint32) int32 { return -emscriptenENOSYS }).Export("__syscall_fstat64")
	env.NewFunctionBuilder().WithFunc(func(_ context.Context, _, _ uint32) int32 { return -emscriptenENOSYS }).Export("__syscall_stat64")
	env.NewFunctionBuilder().WithFunc(func(_ context.Context, _, _ uint32) int32 { return -emscriptenENOSYS }).Export("__syscall_lstat64")
	env.NewFunctionBuilder().WithFunc(func(_ context.Context, _ int32, _, _ uint32, _ int32) int32 { return -emscriptenENOSYS }).Export("__syscall_newfstatat")
	env.NewFunctionBuilder().WithFunc(func(_ context.Context, _, _, _ int32) int32 { return 0 }).Export("__syscall_fcntl64")
	env.NewFunctionBuilder().WithFunc(func(_ context.Context, _, _, _ int32) int32 { return -emscriptenENOSYS }).Export("__syscall_ioctl")
	env.NewFunctionBuilder().WithFunc(func(_ context.Context, _, _, _ int32) int32 { return -emscriptenENOSYS }).Export("__syscall_getdents64")
	env.NewFunctionBuilder().WithFunc(func(_ context.Context, _, _, _ int32) int32 { return -emscriptenENOSYS }).Export("__syscall_unlinkat")
	env.NewFunctionBuilder().WithFunc(func(_ context.Context, _ int32) int32 { return -emscriptenENOSYS }).Export("__syscall_rmdir")
	env.NewFunctionBuilder().WithFunc(func(_ context.Context, _, _, _ int32) int32 { return -emscriptenENOSYS }).Export("__syscall_ftruncate64")

	_, err = env.Instantiate(ctx)
	return err
}

// ErrorString translates a PDFium FPDF_GetLastError() code into a readable message.
func ErrorString(code uint64) string {
	switch code {
	case 0:
		return "success"
	case 1:
		return "unknown error"
	case 2:
		return "file not found or could not be opened"
	case 3:
		return "file not in PDF format or corrupted"
	case 4:
		return "password required or incorrect password"
	case 5:
		return "unsupported security scheme"
	case 6:
		return "page not found or content error"
	case 7:
		return "XFA load error"
	case 8:
		return "XFA layout error"
	default:
		return fmt.Sprintf("error %d", code)
	}
}

// DecodeUTF16LE decodes a NUL-terminated UTF-16LE byte slice returned by PDFium.
func DecodeUTF16LE(raw []byte) string {
	if len(raw) < 2 {
		return ""
	}
	n := len(raw) / 2
	u16 := make([]uint16, 0, n)
	for i := 0; i < n; i++ {
		v := binary.LittleEndian.Uint16(raw[i*2 : i*2+2])
		if v == 0 {
			break
		}
		u16 = append(u16, v)
	}
	return string(utf16.Decode(u16))
}

// Alloc allocates n bytes in the WASM module via fnMalloc.
func Alloc(ctx context.Context, fnMalloc wazeroapi.Function, n uint32) (uint32, error) {
	res, err := fnMalloc.Call(ctx, uint64(n))
	if err != nil {
		return 0, err
	}
	ptr := uint32(res[0])
	if ptr == 0 {
		return 0, fmt.Errorf("pdfium wasm malloc(%d) failed", n)
	}
	return ptr, nil
}

// Free releases a previously allocated WASM pointer when mod is still open.
func Free(ctx context.Context, mod wazeroapi.Module, fnFree wazeroapi.Function, ptr uint32) {
	if ptr != 0 && mod != nil && !mod.IsClosed() && fnFree != nil {
		_, _ = fnFree.Call(ctx, uint64(ptr))
	}
}

// AllocCString allocates and writes a NUL-terminated UTF-8 C string in WASM memory.
func AllocCString(ctx context.Context, mod wazeroapi.Module, fnMalloc wazeroapi.Function, s string) (uint32, error) {
	ptr, err := Alloc(ctx, fnMalloc, uint32(len(s)+1))
	if err != nil {
		return 0, err
	}
	buf := make([]byte, len(s)+1)
	copy(buf, s)
	mod.Memory().Write(ptr, buf)
	return ptr, nil
}

// AllocUTF16LE allocates and writes a NUL-terminated UTF-16LE string in WASM memory.
func AllocUTF16LE(ctx context.Context, mod wazeroapi.Module, fnMalloc wazeroapi.Function, s string) (uint32, error) {
	encoded := utf16.Encode([]rune(s))
	buf := make([]byte, (len(encoded)+1)*2)
	for i, u := range encoded {
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], u)
	}
	ptr, err := Alloc(ctx, fnMalloc, uint32(len(buf)))
	if err != nil {
		return 0, err
	}
	mod.Memory().Write(ptr, buf)
	return ptr, nil
}
