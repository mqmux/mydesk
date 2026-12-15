//go:build windows && amd64

package lan

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"runtime"
	"testing"
	"time"
	"unsafe"
)

func BenchmarkRepairPNG1024(b *testing.B) {
	img := image.NewRGBA(image.Rect(0, 0, 1024, 1024))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(i>>4), byte(i>>12), 85, 255
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		decoded, err := png.Decode(bytes.NewReader(buf.Bytes()))
		if err != nil || imageBGRA(decoded, 1024, 1024)[0] != 85 {
			b.Fatal("PNG repair", err)
		}
	}
}

func BenchmarkLANPackets(b *testing.B) {
	c, _ := makePacketCipher(make([]byte, 36))
	data := make([]byte, 96<<10)
	a := newAssembler()
	start := time.Now()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		now := start.Add(time.Duration(i) * time.Second / 120)
		packets := splitFrame(c, videoFrame{id: uint64(i + 1), codec: codecH264, data: data})
		for _, p := range packets {
			f, err := c.open(p)
			if err != nil {
				b.Fatal(err)
			}
			_, _ = a.add(f, now)
			a.maintenance(now)
		}
	}
}

func BenchmarkViewerCursorQueries(b *testing.B) {
	for i := 0; i < b.N; i++ {
		ucall("GetCapture")
		ucall("GetSystemMetrics", 78)
		ucall("LoadCursorW", 0, 32512)
	}
}

// Time completed passes using a single-pixel staging copy as a fence. No
// capture or window required. Steady state with every repaired tile eligible
// is the worst case because there is no motion to exit the comparison early.
func BenchmarkGPURepairMask1080(b *testing.B) {
	if os.Getenv("MYDESK_LAN_GPU_TEST") != "1" {
		b.Skip("GPU benchmark opt-in")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	r, err := newD3D11(0, 1920, 1080, 1920, 1080)
	if err != nil {
		b.Fatal(err)
	}
	defer r.close()
	if err = r.prepareNativeRepairs(); err != nil {
		b.Fatal(err)
	}
	px := make([]byte, 1920*1080*4)
	mask := bytes.Repeat([]byte{255}, r.mask.w*r.mask.h)
	comCall(r.context, 48, r.source[0].texture, 0, 0, uintptr(unsafe.Pointer(&px[0])), 1920*4, 0)
	comCall(r.context, 48, r.mask.texture, 0, 0, uintptr(unsafe.Pointer(&mask[0])), uintptr(r.mask.w), 0)
	r.rebaseNativeRepair(image.Rect(0, 0, 1920, 1080))
	d := d3dTextureDesc{Width: 1, Height: 1, Mips: 1, ArraySize: 1, Format: 61, Sample: d3dSample{Count: 1}, Usage: 3, CPUAccess: 0x20000}
	var staging uintptr
	hr, _, _ := comCall(r.device, 5, uintptr(unsafe.Pointer(&d)), 0, uintptr(unsafe.Pointer(&staging)))
	if err = d3dError(hr); err != nil {
		b.Fatal(err)
	}
	defer releaseCOM(&staging)
	box := d3dBox{Right: 1, Bottom: 1, Back: 1}
	for i := -1; i < b.N; i++ {
		if i == 0 {
			b.ResetTimer()
		}
		r.checkNativeRepairs()
		r.unbind()
		comCall(r.context, 46, staging, 0, 0, 0, 0, r.nativeMask[r.nativeMaskIndex].texture, 0, uintptr(unsafe.Pointer(&box)))
		var mapped d3dMapped
		hr, _, _ := comCall(r.context, 14, staging, 0, 1, 0, uintptr(unsafe.Pointer(&mapped)))
		if err = d3dError(hr); err != nil {
			b.Fatal(err)
		}
		v := *(*byte)(unsafe.Pointer(mapped.Data))
		comCall(r.context, 15, staging, 0)
		if v != 255 {
			b.Fatal("static repair lost")
		}
	}
}
