//go:build windows

// DXGI Desktop Duplication 采集（P1）：D3D11 + IDXGIOutputDuplication。
//
// 对比 GDI BitBlt（2K 屏 CAPTUREBLT 全屏读回 50~100ms）：duplication 由 DWM
// 直接给出桌面帧，CopyResource 到 staging 纹理后 Map 读回，2K 屏 <10ms；
// AcquireNextFrame 带超时——画面无变化时直接复用上一帧（采集近乎零成本），
// 这正好契合下游"帧差分→无变化不出帧"的管线。
//
// 纯 Go COM 调用（vtable 索引见各常量注释），无 cgo，交叉编译不受影响。
// COM 对象一律以 unsafe.Pointer 持有（而非 uintptr），vtable 走 unsafe.Add，
// 避免 uintptr↔Pointer 互转（go vet unsafeptr 检查 + GC 移动安全性）。
// 锁屏支持：桌面切换（Default↔Winlogon）使 duplication 失效（ACCESS_LOST），
// 重建后即采到新桌面——SYSTEM 服务（P0）下登录前锁屏页同样可采。
package capture

import (
	"fmt"
	"image"
	"log"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	d3d11              = windows.NewLazySystemDLL("d3d11.dll")
	pD3D11CreateDevice = d3d11.NewProc("D3D11CreateDevice")
	pGetIconInfo       = user32.NewProc("GetIconInfo")
)

// ---------- COM 基础设施 ----------

type comGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	iidIDXGIDevice     = comGUID{0x54ec77fa, 0x1377, 0x44e6, [8]byte{0x8c, 0x32, 0x88, 0xfd, 0x5f, 0x44, 0xc8, 0x4c}}
	iidIDXGIOutput1    = comGUID{0x00cddea8, 0x939b, 0x4b83, [8]byte{0xa3, 0x40, 0xa6, 0x85, 0x22, 0x66, 0x66, 0xcc}}
	iidID3D11Texture2D = comGUID{0x6f15aaf2, 0xd208, 0x4e89, [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c}}
)

// comFn 取 COM 对象 vtable 第 idx 个方法（x64 单一调用约定，SyscallN 直调）
func comFn(obj unsafe.Pointer, idx int) uintptr {
	vtbl := *(*unsafe.Pointer)(obj)
	return *(*uintptr)(unsafe.Add(vtbl, uintptr(idx)*unsafe.Sizeof(uintptr(0))))
}

func comRelease(obj unsafe.Pointer) {
	if obj != nil {
		syscall.SyscallN(comFn(obj, 2), uintptr(obj)) // IUnknown::Release
	}
}

func comQueryInterface(obj unsafe.Pointer, iid *comGUID, out *unsafe.Pointer) bool {
	*out = nil
	hr, _, _ := syscall.SyscallN(comFn(obj, 0), uintptr(obj), // IUnknown::QueryInterface
		uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(out)))
	return int32(hr) == 0 && *out != nil
}

// ---------- DXGI/D3D11 结构 ----------

// DXGI_OUTDUPL_FRAME_INFO（52 字节，按 4 字节对齐排布）
type duplFrameInfo struct {
	LastPresentTime           int64
	LastMouseUpdateTime       int64
	AccumulatedFrames         uint32
	RectsCoalesced            int32
	ProtectedContentMaskedOut int32
	PointerPosition           struct{ X, Y, Visible int32 }
	TotalMetadataBufferSize   uint32
	PointerShapeBufferSize    uint32
}

// D3D11_TEXTURE2D_DESC
type tex2dDesc struct {
	Width, Height  uint32
	MipLevels      uint32
	ArraySize      uint32
	Format         uint32
	SampleDesc     struct{ Count, Quality uint32 }
	Usage          uint32
	BindFlags      uint32
	CPUAccessFlags uint32
	MiscFlags      uint32
}

// D3D11_MAPPED_SUBRESOURCE
type mappedSubresource struct {
	pData      unsafe.Pointer
	RowPitch   uint32
	DepthPitch uint32
}

// DXGI_OUTPUT_DESC（DeviceName 64B + RECT 16B + 4 + 4 + 8 = 96B）
type outputDesc struct {
	DeviceName         [32]uint16
	DesktopCoordinates struct{ Left, Top, Right, Bottom int32 }
	AttachedToDesktop  int32
	Rotation           uint32
	Monitor            unsafe.Pointer
}

const (
	d3dDriverTypeHardware = 1
	d3d11SDKVersion       = 7
	dxgiFormatBGRA8UNorm  = 87
	d3d11UsageStaging     = 3
	d3d11CPUAccessRead    = 0x20000
	dxgiErrorWaitTimeout  = 0x887A0027
	dxgiErrorAccessLost   = 0x887A0026
	duplicationAcquireMs  = 100 // AcquireNextFrame 超时：无变化帧的等待上限
	cursorDIBSize         = 128 // 光标离屏 DIB 边长（覆盖高 DPI 大光标）
)

// vtable 索引（IUnknown 占 0-2；IDXGIObject 派生接口从 7 起）：
// IDXGIDevice.GetAdapter=7；IDXGIAdapter.EnumOutputs=7；IDXGIOutput.GetDesc=7；
// IDXGIOutput1.DuplicateOutput=22（IDXGIOutput 18 个方法之后）；
// IDXGIOutputDuplication.GetDesc=7 / AcquireNextFrame=8 / ReleaseFrame=14；
// ID3D11Device.CreateTexture2D=5 / GetImmediateContext=40；
// ID3D11DeviceContext.Map=14 / Unmap=15 / CopyResource=47

type dxgiScreen struct {
	mu      sync.Mutex
	device  unsafe.Pointer // ID3D11Device
	context unsafe.Pointer // ID3D11DeviceContext（immediate）
	output1 unsafe.Pointer // IDXGIOutput1（主输出）
	dup     unsafe.Pointer // IDXGIOutputDuplication（桌面切换后需重建）
	staging unsafe.Pointer // ID3D11Texture2D staging（CPU 可读）
	w, h    int
	lastOK  bool // 已拿到过有效帧（WAIT_TIMEOUT 时复用上一帧）
	failN   int  // DuplicateOutput 连续失败计数（限频日志）

	// 光标叠加：GDI 小 DIB 离屏画光标再 alpha 混合进帧（duplication 帧不含光标）
	curDC, curDIB, curOld uintptr
	curPtr                *byte
}

// OpenDXGI 初始化 D3D11 + 主输出 duplication。失败返回 ok=false（回退 Mag/GDI）
func OpenDXGI() (Screen, bool) {
	s := &dxgiScreen{}
	hr, _, _ := pD3D11CreateDevice.Call(0, d3dDriverTypeHardware, 0, 0, 0, 0,
		d3d11SDKVersion,
		uintptr(unsafe.Pointer(&s.device)), 0, uintptr(unsafe.Pointer(&s.context)))
	if int32(hr) != 0 || s.device == nil {
		log.Printf("[capture] D3D11CreateDevice 失败 hr=0x%08x，回退 Mag", uint32(hr))
		return nil, false
	}
	var dxgiDev, adapter, output unsafe.Pointer
	ok := false
	defer func() {
		comRelease(dxgiDev)
		comRelease(adapter)
		comRelease(output)
		if !ok {
			s.releaseAll()
		}
	}()
	if !comQueryInterface(s.device, &iidIDXGIDevice, &dxgiDev) {
		return nil, false
	}
	if hr, _, _ := syscall.SyscallN(comFn(dxgiDev, 7), uintptr(dxgiDev), // IDXGIDevice::GetAdapter
		uintptr(unsafe.Pointer(&adapter))); int32(hr) != 0 {
		return nil, false
	}
	output = pickPrimaryOutput(adapter)
	if output == nil {
		log.Printf("[capture] 无附着桌面的显示输出，回退 Mag")
		return nil, false
	}
	if !comQueryInterface(output, &iidIDXGIOutput1, &s.output1) {
		return nil, false
	}
	if err := s.rebuildDup(); err != nil {
		return nil, false
	}
	if !s.createStaging() {
		return nil, false
	}
	s.createCursorDIB() // 失败仅失去光标叠加，不致命
	ok = true
	log.Printf("[capture] DXGI Desktop Duplication 已启用（%dx%d）", s.w, s.h)
	return s, true
}

// pickPrimaryOutput 选主输出（桌面坐标含 (0,0)）；无则第一个附着桌面的输出
func pickPrimaryOutput(adapter unsafe.Pointer) unsafe.Pointer {
	var chosen unsafe.Pointer
	for i := 0; ; i++ {
		var out unsafe.Pointer
		hr, _, _ := syscall.SyscallN(comFn(adapter, 7), uintptr(adapter), uintptr(i), // EnumOutputs
			uintptr(unsafe.Pointer(&out)))
		if int32(hr) != 0 || out == nil {
			break // DXGI_ERROR_NOT_FOUND：枚举完
		}
		var d outputDesc
		syscall.SyscallN(comFn(out, 7), uintptr(out), uintptr(unsafe.Pointer(&d))) // GetDesc
		attached := d.AttachedToDesktop != 0
		primary := d.DesktopCoordinates.Left <= 0 && d.DesktopCoordinates.Top <= 0 &&
			d.DesktopCoordinates.Right > 0 && d.DesktopCoordinates.Bottom > 0
		if attached && (primary || chosen == nil) {
			comRelease(chosen)
			chosen = out
			if primary {
				break
			}
		} else {
			comRelease(out)
		}
	}
	return chosen
}

// rebuildDup 建立/重建 duplication（ACCESS_LOST 桌面切换后）。分辨率变化
// 返回持续错误 → 上层 failover 到 Mag（按新分辨率重开），不做原地重建
func (s *dxgiScreen) rebuildDup() error {
	var dup unsafe.Pointer
	hr, _, _ := syscall.SyscallN(comFn(s.output1, 22), uintptr(s.output1), uintptr(s.device), // DuplicateOutput
		uintptr(unsafe.Pointer(&dup)))
	if int32(hr) != 0 {
		s.failN++
		if s.failN == 1 || s.failN%20 == 0 {
			log.Printf("[capture] DXGI DuplicateOutput 失败 hr=0x%08x streak=%d", uint32(hr), s.failN)
		}
		return fmt.Errorf("DuplicateOutput hr=0x%08x", uint32(hr))
	}
	// DXGI_OUTDUPL_DESC：ModeDesc(28B: W,H,RefreshRate,Format,Scanline,Scaling)+Rotation+DesktopImageInSystemMemory
	var desc struct {
		Width, Height uint32
		_             [20]byte
		Rotation      uint32
		_             int32
	}
	syscall.SyscallN(comFn(dup, 7), uintptr(dup), uintptr(unsafe.Pointer(&desc))) // GetDesc
	if s.w != 0 && (int(desc.Width) != s.w || int(desc.Height) != s.h) {
		comRelease(dup)
		return fmt.Errorf("分辨率已变化 %dx%d→%dx%d，切备用源重建", s.w, s.h, desc.Width, desc.Height)
	}
	if s.w == 0 {
		s.w, s.h = int(desc.Width), int(desc.Height)
	}
	comRelease(s.dup)
	s.dup = dup
	s.lastOK = false
	if s.failN > 0 {
		log.Printf("[capture] DXGI duplication 已重建（桌面切换后恢复）")
	}
	s.failN = 0
	return nil
}

// createStaging 创建 CPU 可读 staging 纹理（帧从 GPU 拷回内存的落点）
func (s *dxgiScreen) createStaging() bool {
	d := tex2dDesc{
		Width: uint32(s.w), Height: uint32(s.h),
		MipLevels: 1, ArraySize: 1,
		Format: dxgiFormatBGRA8UNorm, Usage: d3d11UsageStaging,
		CPUAccessFlags: d3d11CPUAccessRead,
	}
	d.SampleDesc.Count = 1
	hr, _, _ := syscall.SyscallN(comFn(s.device, 5), uintptr(s.device), // CreateTexture2D
		uintptr(unsafe.Pointer(&d)), 0, uintptr(unsafe.Pointer(&s.staging)))
	if int32(hr) != 0 || s.staging == nil {
		log.Printf("[capture] CreateTexture2D(staging) 失败 hr=0x%08x", uint32(hr))
		return false
	}
	return true
}

func (s *dxgiScreen) Size() image.Point { return image.Pt(s.w, s.h) }

func (s *dxgiScreen) Frame(buf []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dup == nil {
		if err := s.rebuildDup(); err != nil {
			return nil, err
		}
	}
	var fi duplFrameInfo
	var res unsafe.Pointer
	hr, _, _ := syscall.SyscallN(comFn(s.dup, 8), uintptr(s.dup), duplicationAcquireMs, // AcquireNextFrame
		uintptr(unsafe.Pointer(&fi)), uintptr(unsafe.Pointer(&res)))
	switch h := uint32(hr); {
	case h == dxgiErrorWaitTimeout:
		if s.lastOK {
			return buf[:s.w*s.h*4], nil // 画面无变化：复用上一帧，下游差分自然零产出
		}
		return nil, fmt.Errorf("等待首帧超时")
	case h == dxgiErrorAccessLost:
		comRelease(s.dup)
		s.dup = nil
		return nil, fmt.Errorf("DXGI ACCESS_LOST（桌面切换），下帧重建")
	case h != 0:
		return nil, fmt.Errorf("AcquireNextFrame hr=0x%08x", uint32(hr))
	}
	// 帧资源 → Texture2D → 拷到 staging → Map 读回
	var tex unsafe.Pointer
	if !comQueryInterface(res, &iidID3D11Texture2D, &tex) {
		comRelease(res)
		syscall.SyscallN(comFn(s.dup, 14), uintptr(s.dup)) // ReleaseFrame
		return nil, fmt.Errorf("帧资源非 Texture2D")
	}
	syscall.SyscallN(comFn(s.context, 47), uintptr(s.context), uintptr(s.staging), uintptr(tex)) // CopyResource
	comRelease(tex)
	comRelease(res)
	syscall.SyscallN(comFn(s.dup, 14), uintptr(s.dup)) // ReleaseFrame
	var m mappedSubresource
	hr, _, _ = syscall.SyscallN(comFn(s.context, 14), uintptr(s.context), uintptr(s.staging), 0, 1, 0, // Map(READ)
		uintptr(unsafe.Pointer(&m)))
	if int32(hr) != 0 {
		return nil, fmt.Errorf("Map hr=0x%08x", uint32(hr))
	}
	rowBytes := s.w * 4
	src := unsafe.Slice((*byte)(m.pData), int(m.RowPitch)*s.h)
	for y := 0; y < s.h; y++ {
		copy(buf[y*rowBytes:(y+1)*rowBytes], src[y*int(m.RowPitch):][:rowBytes])
	}
	syscall.SyscallN(comFn(s.context, 15), uintptr(s.context), uintptr(s.staging), 0) // Unmap
	s.lastOK = true
	s.drawCursor(buf)
	return buf[:rowBytes*s.h], nil
}

// drawCursor duplication 帧不含光标——GDI 离屏画光标后按 alpha 混合进帧。
// 热点偏移用 GetIconInfo 修正（热点≠图标左上角，不修正指针位置偏几个像素）
func (s *dxgiScreen) drawCursor(buf []byte) {
	if s.curDC == 0 {
		return
	}
	var ci cursorInfo
	ci.cbSize = uint32(unsafe.Sizeof(ci))
	if r, _, _ := pGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci))); r == 0 || ci.flags&cursorShowing == 0 {
		return
	}
	hx, hy := int32(0), int32(0)
	var ii struct {
		fIcon, xHot, yHot uint32
		hbmMask, hbmColor uintptr
	}
	if r, _, _ := pGetIconInfo.Call(ci.hCursor, uintptr(unsafe.Pointer(&ii))); r != 0 {
		hx, hy = int32(ii.xHot), int32(ii.yHot)
		if ii.hbmMask != 0 {
			pDeleteObject.Call(ii.hbmMask)
		}
		if ii.hbmColor != 0 {
			pDeleteObject.Call(ii.hbmColor)
		}
	}
	n := cursorDIBSize * cursorDIBSize * 4
	clear(unsafe.Slice(s.curPtr, n))
	pDrawIconEx.Call(s.curDC, 0, 0, ci.hCursor, 0, 0, 0, 0, 3) // DI_NORMAL
	cur := unsafe.Slice(s.curPtr, n)
	cx, cy := int(ci.ptX-hx), int(ci.ptY-hy)
	for y := 0; y < cursorDIBSize; y++ {
		fy := cy + y
		if fy < 0 || fy >= s.h {
			continue
		}
		for x := 0; x < cursorDIBSize; x++ {
			fx := cx + x
			if fx < 0 || fx >= s.w {
				continue
			}
			so := (y*cursorDIBSize + x) * 4
			b, g, r, a := cur[so], cur[so+1], cur[so+2], cur[so+3]
			if a == 0 && (b|g|r) == 0 {
				continue // 透明像素
			}
			if a == 0 {
				a = 255 // GDI 不写 alpha 的图标按不透明处理
			}
			do := (fy*s.w + fx) * 4
			if a == 255 {
				buf[do], buf[do+1], buf[do+2], buf[do+3] = b, g, r, 255
			} else {
				ia := 255 - uint32(a)
				buf[do] = byte((uint32(b)*uint32(a) + uint32(buf[do])*ia) / 255)
				buf[do+1] = byte((uint32(g)*uint32(a) + uint32(buf[do+1])*ia) / 255)
				buf[do+2] = byte((uint32(r)*uint32(a) + uint32(buf[do+2])*ia) / 255)
			}
		}
	}
}

// createCursorDIB 光标离屏 DIB（128x128 top-down 32bpp）
func (s *dxgiScreen) createCursorDIB() bool {
	hdc, _, _ := pGetDC.Call(0)
	if hdc == 0 {
		return false
	}
	defer pReleaseDC.Call(0, hdc)
	s.curDC, _, _ = pCreateCompatibleDC.Call(hdc)
	bi := bitmapInfoHeader{Size: uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		Width: cursorDIBSize, Height: -cursorDIBSize, Planes: 1, BitCount: 32}
	s.curDIB, _, _ = pCreateDIBSection.Call(hdc, uintptr(unsafe.Pointer(&bi)), 0,
		uintptr(unsafe.Pointer(&s.curPtr)), 0, 0)
	if s.curDIB == 0 || s.curPtr == nil {
		pDeleteDC.Call(s.curDC)
		s.curDC = 0
		return false
	}
	s.curOld, _, _ = pSelectObject.Call(s.curDC, s.curDIB)
	return true
}

// Close 空操作（进程级单例，语义同 gdiScreen.Close：进程退出由 OS 回收）
func (s *dxgiScreen) Close() {}

func (s *dxgiScreen) releaseAll() {
	comRelease(s.dup)
	comRelease(s.staging)
	comRelease(s.output1)
	comRelease(s.context)
	comRelease(s.device)
	s.dup, s.staging, s.output1, s.context, s.device = nil, nil, nil, nil, nil
}
