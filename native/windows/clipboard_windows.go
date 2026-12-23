package main

// 剪贴板：存下现在的、写入要贴的文字、贴完原样还回去（同 macOS 版：图片、文件、富文本都能还回去）。
// Windows 的剪贴板一次只能有一个窗口打开，所以这些都在消息窗口那个线程上做，打开时带上它当主人
// （不带主人的话 EmptyClipboard 之后 SetClipboardData 会失败）。

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// 不是一块内存、而是 GDI 句柄的几种格式：拷不了字节，跳过。图片另有 CF_DIB / CF_DIBV5 两种字节格式，
// 系统会互相转换，图片照样还得回去
func isHandleFormat(format uint32) bool {
	switch format {
	case 2 /* CF_BITMAP */, 3 /* CF_METAFILEPICT */, 9 /* CF_PALETTE */, 14, /* CF_ENHMETAFILE */
		0x80 /* CF_OWNERDISPLAY */, 0x82 /* CF_DSPBITMAP */, 0x83 /* CF_DSPMETAFILEPICT */, 0x8E /* CF_DSPENHMETAFILE */ :
		return true
	}
	// CF_GDIOBJFIRST..CF_GDIOBJLAST：私有的 GDI 句柄
	return format >= 0x300 && format <= 0x3FF
}

type clipboardEntry struct {
	format uint32
	data   []byte
}

type clipboard struct {
	owner uintptr
	// 剪贴板管理工具、系统的"剪贴板历史"和云同步认的约定：带这些格式的内容是临时的，不要记、不要传
	exclude, history, cloud uint32
	// 延迟交出的文字（SetClipboardData 传 0）：只有目标应用响应粘贴调 GetClipboardData 时系统才发 WM_RENDERFORMAT
	pending  []byte
	consumed bool
	owned    bool
}

func newClipboard(owner uintptr) *clipboard {
	register := func(name string) uint32 {
		format, _, _ := procRegisterClipboardFormat.Call(uintptr(unsafe.Pointer(utf16Ptr(name))))
		return uint32(format)
	}
	return &clipboard{
		owner:   owner,
		exclude: register("ExcludeClipboardContentFromMonitorProcessing"),
		history: register("CanIncludeInClipboardHistory"),
		cloud:   register("CanUploadToCloudClipboard"),
	}
}

// 打开剪贴板。别的程序正开着它（比如正调 GetClipboardData 等我们的 WM_RENDERFORMAT）时会失败：
// 先派发一次跨线程同步消息让对方拿完数据释放锁，再等几下重试；不能久等，同一个线程还要处理键盘钩子
func (c *clipboard) open() error {
	for attempt := 0; attempt < 10; attempt++ {
		pumpSentMessages()
		if ok, _, _ := procOpenClipboard.Call(c.owner); ok != 0 {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	pumpSentMessages()
	if ok, _, _ := procOpenClipboard.Call(c.owner); ok != 0 {
		return nil
	}
	return errors.New("剪贴板被别的程序占着")
}

func (c *clipboard) close() { procCloseClipboard.Call() }

// 一块全局内存里的字节
func globalBytes(handle uintptr) ([]byte, bool) {
	size, _, _ := procGlobalSize.Call(handle)
	pointer, _, _ := procGlobalLock.Call(handle)
	if pointer == 0 {
		return nil, false
	}
	defer procGlobalUnlock.Call(handle)
	data := make([]byte, size)
	copy(data, unsafe.Slice((*byte)(unsafe.Pointer(pointer)), size))
	return data, true
}

// 把字节放进剪贴板的一种格式。成功之后那块内存归系统，失败了要自己释放
func (c *clipboard) put(format uint32, data []byte) bool {
	size := len(data)
	if size == 0 {
		// 有的格式只看"有没有"，内容是空的；GlobalAlloc 不收 0 字节
		size = 1
	}
	handle, _, _ := procGlobalAlloc.Call(gmemMoveable, uintptr(size))
	if handle == 0 {
		return false
	}
	pointer, _, _ := procGlobalLock.Call(handle)
	if pointer == 0 {
		procGlobalFree.Call(handle)
		return false
	}
	copy(unsafe.Slice((*byte)(unsafe.Pointer(pointer)), size), data)
	procGlobalUnlock.Call(handle)
	if ok, _, _ := procSetClipboardData.Call(uintptr(format), handle); ok == 0 {
		procGlobalFree.Call(handle)
		return false
	}
	return true
}

// 剪贴板里现在每一种能拷的格式
func (c *clipboard) snapshot() ([]clipboardEntry, error) {
	if err := c.open(); err != nil {
		return nil, err
	}
	defer c.close()
	var entries []clipboardEntry
	for format := uint32(0); ; {
		next, _, _ := procEnumClipboardFormats.Call(uintptr(format))
		if next == 0 {
			break
		}
		format = uint32(next)
		if isHandleFormat(format) {
			continue
		}
		handle, _, _ := procGetClipboardData.Call(uintptr(format))
		if handle == 0 {
			continue
		}
		if data, ok := globalBytes(handle); ok {
			entries = append(entries, clipboardEntry{format, data})
		}
	}
	return entries, nil
}

func (c *clipboard) restore(entries []clipboardEntry) error {
	if err := c.open(); err != nil {
		return err
	}
	defer c.close()
	return c.restoreOpen(entries)
}

func (c *clipboard) restoreOpen(entries []clipboardEntry) error {
	c.pending = nil
	c.owned = false
	procEmptyClipboard.Call()
	restored := 0
	for _, entry := range entries {
		if c.put(entry.format, entry.data) {
			restored++
		}
	}
	if restored < len(entries) {
		return fmt.Errorf("只还原了 %d 种格式里的 %d 种", len(entries), restored)
	}
	return nil
}

// 文字按 CF_UNICODETEXT 的样子：UTF-16、以 0 结尾。文字里不会有 NUL（真有的话截在那里）
func utf16Bytes(text string) []byte {
	if i := strings.IndexByte(text, 0); i >= 0 {
		text = text[:i]
	}
	units, _ := syscall.UTF16FromString(text)
	return unsafe.Slice((*byte)(unsafe.Pointer(&units[0])), len(units)*2)
}

// 写入普通文字（不带临时标记，留在剪贴板和剪贴板历史里供用户自己粘贴）
func (c *clipboard) writeText(text string) error {
	if err := c.open(); err != nil {
		return err
	}
	defer c.close()
	return c.writeTextOpen(text)
}

func (c *clipboard) writeTextOpen(text string) error {
	c.pending = nil
	c.owned = false
	if ok, _, _ := procEmptyClipboard.Call(); ok == 0 {
		return errors.New("写不进剪贴板")
	}
	if !c.put(cfUnicodeText, utf16Bytes(text)) {
		return errors.New("写不进剪贴板")
	}
	return nil
}

// 贴字等待期结束后的收尾：先拿剪贴板锁（open 期间会顺带放行刚好撞在边界上的 WM_RENDERFORMAT），
// 持锁期间没有别的进程能再改 consumed 或 owned，按最终状态就地还原或留字
func (c *clipboard) settle(saved []clipboardEntry, restorable bool, text string) (consumed, wrote bool, err error) {
	pumpSentMessages()
	if c.consumed && !c.owned {
		return true, true, nil
	}
	if openErr := c.open(); openErr != nil {
		return c.consumed, c.consumed, openErr
	}
	defer c.close()
	consumed = c.consumed
	switch settlePaste(consumed, c.owned, restorable) {
	case pasteRestore:
		return consumed, true, c.restoreOpen(saved)
	case pasteKeepText:
		writeErr := c.writeTextOpen(text)
		return consumed, writeErr == nil, writeErr
	default:
		return consumed, true, nil
	}
}

// 按需写入临时文字：先在剪贴板里占下 CF_UNICODETEXT 的空位（延迟渲染）并标成临时内容。
// EmptyClipboard 会向旧主人发 WM_DESTROYCLIPBOARD（旧主人就是自己时同步走完 lostOwnership），所以 pending 放在它后面赋值
func (c *clipboard) writeLazyTransientText(text string) error {
	if err := c.open(); err != nil {
		return err
	}
	defer c.close()
	if ok, _, _ := procEmptyClipboard.Call(); ok == 0 {
		return errors.New("写不进剪贴板")
	}
	// 延迟渲染传 hMem = 0 时内核成功也返回 0，不能单看 ret == 0；要结合 GetLastError（Go 调用前已清零）和格式是否已在剪贴板里判断
	ret, _, lastErr := procSetClipboardData.Call(uintptr(cfUnicodeText), 0)
	if errno, _ := lastErr.(syscall.Errno); ret == 0 && errno != 0 {
		return errors.New("写不进剪贴板")
	}
	if !c.hasFormat(cfUnicodeText) {
		return errors.New("写不进剪贴板")
	}
	c.pending = utf16Bytes(text)
	c.consumed = false
	c.owned = true
	zero := []byte{0, 0, 0, 0}
	c.put(c.exclude, zero)
	c.put(c.history, zero)
	c.put(c.cloud, zero)
	return nil
}

// WM_RENDERFORMAT：剪贴板已经由系统替读的那一方打开，只调 SetClipboardData，不能再 OpenClipboard 或 EmptyClipboard
func (c *clipboard) renderFormat(format uint32) {
	if format != cfUnicodeText || c.pending == nil {
		return
	}
	if c.put(cfUnicodeText, c.pending) {
		c.pending = nil
		c.consumed = true
	}
}

// WM_RENDERALLFORMATS：窗口销毁前系统还没打开剪贴板；仍归我们管时把字补进去，免得退出后剪贴板里留空壳
func (c *clipboard) renderAllFormats() {
	if c.pending == nil || !c.owned {
		return
	}
	data := c.pending
	c.pending = nil
	if err := c.open(); err != nil {
		return
	}
	defer c.close()
	if owner, _, _ := procGetClipboardOwner.Call(); owner == c.owner {
		c.put(cfUnicodeText, data)
	}
}

// WM_DESTROYCLIPBOARD：别的程序（或我们自己下次 EmptyClipboard）接管了剪贴板
func (c *clipboard) lostOwnership() {
	c.pending = nil
	c.owned = false
}

// 读出剪贴板里的文字（自检、取选区的模拟复制用）。没有文字格式是空的、err 是 nil；打不开、锁不住是 err
func (c *clipboard) readText() (string, error) {
	if err := c.open(); err != nil {
		return "", err
	}
	defer c.close()
	handle, _, _ := procGetClipboardData.Call(cfUnicodeText)
	if handle == 0 {
		return "", nil
	}
	data, ok := globalBytes(handle)
	if !ok {
		return "", errors.New("剪贴板里的文字锁不住（GlobalLock 失败）")
	}
	if len(data) < 2 {
		return "", nil
	}
	return syscall.UTF16ToString(unsafe.Slice((*uint16)(unsafe.Pointer(&data[0])), len(data)/2)), nil
}

// 碰剪贴板的活一件一件来：贴字、取选区的模拟复制都是"存下 → 改 → 等 → 还原"，两件交叠的话剪贴板会被还原成
// 另一件存下的东西，还可能把用户原来复制的字当成选区。排在一个 goroutine 上，按交进来的顺序做，不在钩子线程上等
var clipboardJobs = make(chan func(), 16)

func startClipboardJobs() {
	go func() {
		for job := range clipboardJobs {
			job()
		}
	}()
}

func (c *clipboard) hasFormat(format uint32) bool {
	ok, _, _ := procIsClipboardFormatAvail.Call(uintptr(format))
	return ok != 0
}
