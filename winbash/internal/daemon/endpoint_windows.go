//go:build windows

package daemon

import (
	"errors"
	"fmt"
	"io"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	endpointDelete     = 0x00010000
	endpointReadCtrl   = 0x00020000
	endpointReadAttrs  = 0x00000080
	errorInvalidHandle = syscall.Errno(6)
	endpointDesired    = syscall.GENERIC_READ | syscall.GENERIC_WRITE | endpointReadCtrl
	// 共享模式刻意只有 READ：FILE_SHARE_WRITE 会允许别的进程在 ACL 收紧前
	// 打开写句柄并在 token 写入后读取；FILE_SHARE_DELETE 会允许改名/删除路径，
	// 使按路径调用的 icacls 可能落到替换目标上。只共享读也让 Ready 期间的
	// os.ReadFile 仍能读到空文件。
	endpointShare       = syscall.FILE_SHARE_READ
	endpointOpenFlags   = syscall.FILE_ATTRIBUTE_NORMAL | syscall.FILE_FLAG_OPEN_REPARSE_POINT | syscall.FILE_FLAG_BACKUP_SEMANTICS
	fileDispositionInfo = 4
)

var procSetFileInformationByHandle = syscall.NewLazyDLL("kernel32.dll").NewProc("SetFileInformationByHandle")

// endpointFile 是发布期间持有的同一个端点文件句柄。共享模式只有 READ：
// 收紧 ACL、Ready、写 token 期间其他进程不能写入/删除/改名该路径（也不能改名其父目录），
// 因此按路径调用的 icacls 不会被重定向到替换目标；token 写入、fsync 与失败清理都走该句柄。
type endpointFile struct {
	handle syscall.Handle
	path   string
	info   syscall.ByHandleFileInformation
}

// checkEndpointPath 在抢启动锁/读取旧端点之前先按不跟随 reparse point 的方式
// 检查已有路径：符号链接/junction 与目录直接拒绝，避免锁预检沿链接读取目标。
func checkEndpointPath(path string) error {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := syscall.CreateFile(name, endpointReadAttrs,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, endpointOpenFlags, 0)
	if err != nil {
		if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) || errors.Is(err, syscall.ERROR_PATH_NOT_FOUND) {
			return nil
		}
		return nil // 其余打开错误留给随后的锁/创建步骤按原语义报告
	}
	defer syscall.CloseHandle(h)
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &info); err != nil {
		return fmt.Errorf("查询端口文件信息失败: %w", err)
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("端点路径是 reparse point（符号链接/junction），拒绝使用")
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return errors.New("端点路径是目录，拒绝使用")
	}
	return nil
}

func openEndpointFile(path string) (*endpointFile, error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(name, endpointDesired, endpointShare, nil, syscall.OPEN_EXISTING, endpointOpenFlags, 0)
	existing := err == nil
	if err != nil {
		if !errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) && !errors.Is(err, syscall.ERROR_PATH_NOT_FOUND) {
			return nil, fmt.Errorf("打开端口文件失败: %w", err)
		}
		h, err = syscall.CreateFile(name, endpointDesired, endpointShare, nil, syscall.CREATE_NEW, endpointOpenFlags, 0)
		if err != nil {
			if errors.Is(err, syscall.ERROR_FILE_EXISTS) || errors.Is(err, syscall.ERROR_ALREADY_EXISTS) {
				return nil, fmt.Errorf("创建端口文件时路径被并发占用: %w", err)
			}
			return nil, fmt.Errorf("创建端口文件失败: %w", err)
		}
	}
	f := &endpointFile{handle: h, path: path}
	if err := f.inspect(); err != nil {
		_ = f.close()
		return nil, err
	}
	if existing {
		if _, err := syscall.SetFilePointer(f.handle, 0, nil, 0); err != nil {
			_ = f.close()
			return nil, fmt.Errorf("定位端口文件失败: %w", err)
		}
		if err := syscall.SetEndOfFile(f.handle); err != nil {
			_ = f.close()
			return nil, fmt.Errorf("清空端口文件失败: %w", err)
		}
	}
	return f, nil
}

func (f *endpointFile) inspect() error {
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(f.handle, &info); err != nil {
		return fmt.Errorf("查询端口文件信息失败: %w", err)
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("端点路径是 reparse point（符号链接/junction），拒绝使用")
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return errors.New("端点路径是目录，拒绝使用")
	}
	ft, err := syscall.GetFileType(f.handle)
	if err != nil {
		return fmt.Errorf("查询端口文件类型失败: %w", err)
	}
	if ft != syscall.FILE_TYPE_DISK {
		return fmt.Errorf("端点路径不是普通磁盘文件（类型 %d），拒绝使用", ft)
	}
	f.info = info
	return nil
}

func (f *endpointFile) sameIdentity(info syscall.ByHandleFileInformation) bool {
	return info.VolumeSerialNumber == f.info.VolumeSerialNumber &&
		info.FileIndexHigh == f.info.FileIndexHigh &&
		info.FileIndexLow == f.info.FileIndexLow
}

// verifyPath 确认路径仍指向已打开的文件且不是 reparse point/目录。
// 正常路径由共享模式锁定；这一步兜住父目录被替换等异常情况。
func (f *endpointFile) verifyPath() error {
	name, err := syscall.UTF16PtrFromString(f.path)
	if err != nil {
		return err
	}
	h, err := syscall.CreateFile(name, endpointReadAttrs,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, endpointOpenFlags, 0)
	if err != nil {
		return fmt.Errorf("核对端口文件路径失败: %w", err)
	}
	defer syscall.CloseHandle(h)

	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &info); err != nil {
		return fmt.Errorf("核对端口文件路径失败: %w", err)
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("端口路径已变成 reparse point（符号链接/junction）")
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return errors.New("端口路径已变成目录")
	}
	if !f.sameIdentity(info) {
		return errors.New("端口路径已指向另一个文件（可能被替换）")
	}
	return nil
}

// removeEmptyEndpointPath 按不跟随 reparse point 的句柄检查并删除空端点文件。
// 供独立清理入口使用；发布流程自身的清理走已持有、已核对身份的 endpointFile。
func removeEmptyEndpointPath(path string) error {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := syscall.CreateFile(name, endpointDelete|endpointReadAttrs,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, endpointOpenFlags, 0)
	if err != nil {
		if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) || errors.Is(err, syscall.ERROR_PATH_NOT_FOUND) {
			return nil
		}
		return err
	}
	defer syscall.CloseHandle(h)
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("端点路径是 reparse point，拒绝清理")
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return errors.New("端点路径是目录，拒绝清理")
	}
	if size := uint64(info.FileSizeHigh)<<32 | uint64(info.FileSizeLow); size != 0 {
		return fmt.Errorf("端口文件已有内容（%d 字节），拒绝删除非空文件", size)
	}
	var del byte = 1
	r, _, callErr := procSetFileInformationByHandle.Call(
		uintptr(h), fileDispositionInfo, uintptr(unsafe.Pointer(&del)), 1)
	runtime.KeepAlive(&del)
	if r == 0 {
		return fmt.Errorf("标记删除端口文件失败: %w", callErr)
	}
	return nil
}

func (f *endpointFile) writeAndSync(data []byte) error {
	if _, err := syscall.SetFilePointer(f.handle, 0, nil, 0); err != nil {
		return fmt.Errorf("定位端口文件失败: %w", err)
	}
	for len(data) > 0 {
		var n uint32
		if err := syscall.WriteFile(f.handle, data, &n, nil); err != nil {
			return fmt.Errorf("写端口文件失败: %w", err)
		}
		if n == 0 {
			return fmt.Errorf("写端口文件失败: %w", io.ErrShortWrite)
		}
		data = data[n:]
	}
	if err := syscall.FlushFileBuffers(f.handle); err != nil {
		return fmt.Errorf("同步端口文件失败: %w", err)
	}
	return nil
}

func (f *endpointFile) removeEmpty() error {
	if f.handle == 0 {
		return nil
	}
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(f.handle, &info); err != nil {
		return fmt.Errorf("查询端口文件大小失败: %w", err)
	}
	size := uint64(info.FileSizeHigh)<<32 | uint64(info.FileSizeLow)
	if size != 0 {
		return fmt.Errorf("端口文件已有内容（%d 字节），拒绝删除非空文件", size)
	}
	return f.remove()
}

// remove 先关闭发布句柄，再按路径重开并核对文件身份后才标记删除。
// 发布句柄不共享 WRITE/DELETE，期间路径无法被改名/替换；重开时身份核对确保
// 即使关闭与重开之间路径被替换也绝不删除不属于本实例的文件。
func (f *endpointFile) remove() error {
	if f.handle == 0 {
		return nil
	}
	if err := f.close(); err != nil {
		return fmt.Errorf("关闭端口文件句柄失败: %w", err)
	}
	name, err := syscall.UTF16PtrFromString(f.path)
	if err != nil {
		return err
	}
	h, err := syscall.CreateFile(name, endpointDelete|endpointReadAttrs,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, endpointOpenFlags, 0)
	if err != nil {
		if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) || errors.Is(err, syscall.ERROR_PATH_NOT_FOUND) {
			return nil
		}
		return fmt.Errorf("重新打开端口文件清理失败: %w", err)
	}
	defer syscall.CloseHandle(h)
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &info); err != nil {
		return fmt.Errorf("核对端口文件身份失败: %w", err)
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("端口路径已变成 reparse point，拒绝删除替换目标")
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0 || !f.sameIdentity(info) {
		return errors.New("端口路径已指向另一个文件，拒绝删除不属于本实例的文件")
	}
	var del byte = 1
	r, _, callErr := procSetFileInformationByHandle.Call(
		uintptr(h), fileDispositionInfo, uintptr(unsafe.Pointer(&del)), 1)
	runtime.KeepAlive(&del)
	if r == 0 {
		return fmt.Errorf("标记删除端口文件失败: %w", callErr)
	}
	return nil
}

func (f *endpointFile) close() error {
	if f.handle == 0 {
		return nil
	}
	err := syscall.CloseHandle(f.handle)
	f.handle = 0
	if err != nil && !errors.Is(err, errorInvalidHandle) {
		return err
	}
	return nil
}
