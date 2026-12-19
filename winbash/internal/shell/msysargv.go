// 本文件处理 ③ 层里一类需要**单独一套 argv 编码**的目标:MSYS/Cygwin 系程序。
//
// 为什么不能一套走到底:Windows 上「父进程 → 子进程」的参数是拼成一整条命令行
// 字符串传下去的,由**子进程自己**按它认的规则再拆回 argv。这套规则不是 ABI 里
// 钉死的,各 runtime 各写各的:
//
//	syscall.EscapeArg(Go 默认,MSVC CRT 规则):" 表示字面双引号,\ 是转义符
//	MSYS/Cygwin 的 build_argv(bash 规则):     \ 完全不做转义,引号内外都是字面
//
// 两套规则不兼容,而 Go 只会拼前者。于是凡是从我们(原生进程)启动 MSYS 程序,
// 参数里的双引号就会被 build_argv 解析成「字面 \ + 引号结束」:
//
//	awk 'NR==1{print "quoted-ok"}' file  →  awk 收到 NR==1{print \quoted-ok\}
//	                                       → "backslash not last character on line"
//
// 原生 exe(node、git for Windows)走 MSVC 规则,所以它们一点没受影响 —— 这也解释了
// 为什么这个缺口只在 awk/sed/find/grep 这些 usr\bin 程序上露头。
package shell

import (
	"bytes"
	"container/list"
	"encoding/binary"
	"io"
	"os"
	"strings"
	"sync"
)

// quoteMSYSArg 把单个参数编码成 MSYS build_argv 能原样还原的形式。
//
// 实测出来的 build_argv 规则(16 个用例字符级还原,见 msysargv_test.go):
//
//  1. ' 与 " 都是引号符;引号内的**另一种**引号是字面字符
//  2. \ 在引号内外**都不做转义**,永远按字面收 —— 所以 bash 那套 'a'\”b'
//     拆分技巧在这里完全无效(build_argv 不认转义序列)
//  3. 相邻的引号段会**拼接**成同一个 argv 元素:'a'"b" 得到 ab
//
// 由 1 与 3 得出唯一完备的编码:按字符选引号 —— 含 ' 的段用 " 包,其余段用 '
// 包,逐段拼接。每个字符只可能落进其中一种段,所以任意字节串都能表达,不需要
// 任何转义,也就绕开了规则 2 那个「没有转义」的死角。
//
// 空串编为 ”:bash 里 `cmd ”` 就是一个空参数,build_argv 同样会还原成空串。
func quoteMSYSArg(s string) string {
	if s == "" {
		return "''"
	}
	var b strings.Builder
	// 按字节走而不是按 rune:UTF-8 多字节序列的每个字节都 >= 0x80,
	// 不可能与 '\'' 或 '"' 撞上,所以字节级切分对非 ASCII 是安全的。
	for i := 0; i < len(s); {
		if s[i] == '\'' {
			// 这一段含单引号,只能用双引号包;双引号内的 " 会终止引号,
			// 所以段落必须在 " 处断开(剩下的部分回到下面的单引号分支)。
			j := i
			for j < len(s) && s[j] != '"' {
				j++
			}
			b.WriteByte('"')
			b.WriteString(s[i:j])
			b.WriteByte('"')
			i = j
			continue
		}
		// 其余情况(包括含 " 与 \ 的段)用单引号包:单引号内一切都是字面。
		j := i
		for j < len(s) && s[j] != '\'' {
			j++
		}
		b.WriteByte('\'')
		b.WriteString(s[i:j])
		b.WriteByte('\'')
		i = j
	}
	return b.String()
}

// msysBinaryCache 缓存 isMSYSBinary 的判定，并随文件身份/大小/mtime 变化失效。
type msysCacheEntry struct {
	path   string
	info   os.FileInfo
	result bool
}

const maxMSYSBinaryCacheEntries = 1024

type msysBinaryCacheState struct {
	mu      sync.Mutex
	lru     *list.List
	entries map[string]*list.Element
}

func newMSYSBinaryCache() *msysBinaryCacheState {
	return &msysBinaryCacheState{lru: list.New(), entries: make(map[string]*list.Element)}
}

func (c *msysBinaryCacheState) load(path string, info os.FileInfo) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[path]
	if !ok {
		return false, false
	}
	e := elem.Value.(msysCacheEntry)
	if e.info == nil || e.info.Size() != info.Size() || !e.info.ModTime().Equal(info.ModTime()) || !os.SameFile(e.info, info) {
		delete(c.entries, path)
		c.lru.Remove(elem)
		return false, false
	}
	c.lru.MoveToFront(elem)
	return e.result, true
}

func (c *msysBinaryCacheState) store(path string, info os.FileInfo, result bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[path]; ok {
		elem.Value = msysCacheEntry{path: path, info: info, result: result}
		c.lru.MoveToFront(elem)
	} else {
		elem := c.lru.PushFront(msysCacheEntry{path: path, info: info, result: result})
		c.entries[path] = elem
	}
	for len(c.entries) > maxMSYSBinaryCacheEntries {
		elem := c.lru.Back()
		if elem == nil {
			break
		}
		delete(c.entries, elem.Value.(msysCacheEntry).path)
		c.lru.Remove(elem)
	}
}

var msysBinaryCache = newMSYSBinaryCache()

// msysRuntimeDLLs 是各代 MSYS/Cygwin runtime 的 DLL 名。命中任意一个就说明
// 这个 exe 的 argv 由 build_argv 解析。
var msysRuntimeDLLs = []string{"msys-2.0.dll", "msys-1.0.dll", "cygwin1.dll"}

// isMSYSBinary 判断 abs 指向的是不是 MSYS/Cygwin 系程序(决定用哪套 argv 编码)。
//
// 判定靠 PE 导入表:导入 msys-2.0.dll / cygwin1.dll 的就是。实测
// usr\bin\awk.exe sed.exe find.exe env.exe bash.exe sort.exe xargs.exe → true,
// mingw64\bin\git.exe、System32\cmd.exe、System32\find.exe → false。
//
// 试过但**不行**的两条路:
//
//	debug/pe 的 ImportedLibraries() —— 它按段名 ".idata" 找导入表,而 Git Bash 的
//	                                  exe 与 cmd.exe 都把导入表放在别的段里,于是
//	                                  它对**所有**文件都返回空表,拿不到任何结论。
//	                                     恒为空的判据比没有判据更危险。
//	在文件里搜 "msys-2.0.dll" 字节串 —— 会**自指**:winbash.exe 里本来就带着这几个
//	                                  字面量,于是它把自己判成 MSYS 程序,嵌套调用
//	                                  (`winbash -c ...` 走 ③ 层)当场把参数拼坏。
//	                                  冒烟脚本的「嵌套也拿到管道内容」就是这么红的。
//
// 读不出来(非 PE 文件、权限不足)按 false 处理 —— 保持现状,即沿用 Go 默认编码。
// 宁可没修好也不要乱改:原生目标的参数若被我们套上 MSYS 引号,node、git 收到的
// 就是带引号的字面串,那是更坏的破坏。
//
// 只按需有界读取 PE 头、段表、导入描述符与 DLL 名，不把整个可执行文件读入内存；
// 缓存按文件身份、大小与 mtime 判定是否仍可复用。
func isMSYSBinary(abs string) bool {
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		return false
	}
	if result, ok := msysBinaryCache.load(abs, info); ok {
		return result
	}
	v := importsMSYSRuntime(abs, info.Size())
	msysBinaryCache.store(abs, info, v)
	return v
}

func importsMSYSRuntime(abs string, size int64) bool {
	f, err := os.Open(abs)
	if err != nil {
		return false
	}
	defer f.Close()
	for _, dll := range importedDLLsFrom(f, size) {
		for _, want := range msysRuntimeDLLs {
			if strings.EqualFold(dll, want) {
				return true
			}
		}
	}
	return false
}

// importedDLLs 保留字节切片入口，供内存中的 PE 测试/调用使用。
func importedDLLs(data []byte) []string {
	return importedDLLsFrom(bytes.NewReader(data), int64(len(data)))
}

// importedDLLsFrom 按 PE 规范走 DataDirectory[1](导入表)读出所有被导入的 DLL 名。
//
// 不依赖段名(那正是 debug/pe 失败的坑),只按 RVA 找数据 —— 导入表在 .idata、
// .rdata 还是别的段里都能读到。不是合法 PE 就返回 nil。所有读取有界：头部与
// 段表固定上限，导入描述符最多 maxImportDescriptors 个，DLL 名最多
// maxDLLNameBytes 字节，不随文件体积增长。
func importedDLLsFrom(r io.ReaderAt, size int64) []string {
	const (
		pe32Magic     = 0x10b
		pe32PlusMagic = 0x20b
		sizeOfSection = 40
		maxSections   = 256
		maxImports    = 256
		maxDLLName    = 512
	)
	if r == nil || size < 0x40 {
		return nil
	}
	readAt := func(off int64, n int) ([]byte, bool) {
		if off < 0 || n < 0 || off > size || int64(n) > size-off {
			return nil, false
		}
		buf := make([]byte, n)
		if got, err := r.ReadAt(buf, off); got != n || (err != nil && int64(got) != size-off) {
			return nil, false
		}
		return buf, true
	}

	dos, ok := readAt(0, 0x40)
	if !ok || dos[0] != 'M' || dos[1] != 'Z' {
		return nil
	}
	peOff := int64(binary.LittleEndian.Uint32(dos[0x3c:]))
	if peOff < 0 || peOff > size-4 {
		return nil
	}
	peSig, ok := readAt(peOff, 4)
	if !ok || !bytes.Equal(peSig, []byte("PE\x00\x00")) {
		return nil
	}
	coff, ok := readAt(peOff+4, 20)
	if !ok {
		return nil
	}
	numSections := int(binary.LittleEndian.Uint16(coff[2:]))
	optSize := int64(binary.LittleEndian.Uint16(coff[16:]))
	if numSections <= 0 || numSections > maxSections || optSize < 2 {
		return nil
	}
	optOff := peOff + 24
	magicBuf, ok := readAt(optOff, 2)
	if !ok {
		return nil
	}
	magic := binary.LittleEndian.Uint16(magicBuf)
	var needed = int64(0)
	var importDirOff = 0
	var dirCountOff = 0
	switch magic {
	case pe32Magic:
		needed, importDirOff, dirCountOff = 112, 104, 92
	case pe32PlusMagic:
		needed, importDirOff, dirCountOff = 128, 120, 108
	default:
		return nil
	}
	if optSize < needed {
		return nil
	}
	opt, ok := readAt(optOff, int(needed))
	if !ok {
		return nil
	}
	// DataDirectory[1] is only present when NumberOfRvaAndSizes >= 2.
	// Refusing a truncated directory avoids interpreting arbitrary optional
	// header bytes as an import RVA on malformed images.
	if binary.LittleEndian.Uint32(opt[dirCountOff:]) < 2 {
		return nil
	}
	importRVA := binary.LittleEndian.Uint32(opt[importDirOff:])
	importSize := binary.LittleEndian.Uint32(opt[importDirOff+4:])
	if importRVA == 0 || importSize < 20 {
		return nil
	}

	secBytes, ok := readAt(optOff+optSize, numSections*sizeOfSection)
	if !ok {
		return nil
	}
	type section struct {
		va, virtualSize, rawSize, rawPtr uint32
	}
	sections := make([]section, numSections)
	for i := range sections {
		sh := secBytes[i*sizeOfSection:]
		sections[i] = section{
			va:          binary.LittleEndian.Uint32(sh[12:]),
			virtualSize: binary.LittleEndian.Uint32(sh[8:]),
			rawSize:     binary.LittleEndian.Uint32(sh[16:]),
			rawPtr:      binary.LittleEndian.Uint32(sh[20:]),
		}
	}
	rvaToOffset := func(rva uint32) (int64, bool) {
		for _, s := range sections {
			sectionSize := s.virtualSize
			if s.rawSize > sectionSize {
				sectionSize = s.rawSize
			}
			if sectionSize == 0 || uint64(rva) < uint64(s.va) || uint64(rva)-uint64(s.va) >= uint64(sectionSize) {
				continue
			}
			delta := uint64(rva) - uint64(s.va)
			// The virtual tail has no bytes in the file. It may be addressable
			// in memory, but it cannot contain an import descriptor or name.
			if delta >= uint64(s.rawSize) {
				continue
			}
			off := int64(delta) + int64(s.rawPtr)
			if off >= 0 && off < size {
				return off, true
			}
		}
		return 0, false
	}

	impOff, ok := rvaToOffset(importRVA)
	if !ok {
		return nil
	}
	var out []string
	var desc [20]byte
	for i := 0; i < maxImports; i++ {
		if uint64(i)*uint64(len(desc))+uint64(len(desc)) > uint64(importSize) {
			break
		}
		dOff := impOff + int64(i*20)
		if dOff < 0 || dOff > size-20 {
			break
		}
		if got, err := r.ReadAt(desc[:], dOff); got != 20 || (err != nil && got != 20) {
			break
		}
		if desc == ([20]byte{}) {
			break
		}
		nameRVA := binary.LittleEndian.Uint32(desc[12:])
		if nameRVA == 0 {
			break
		}
		nameOff, ok := rvaToOffset(nameRVA)
		if !ok {
			break
		}
		rem := size - nameOff
		if rem <= 0 {
			break
		}
		n := maxDLLName
		if rem < int64(n) {
			n = int(rem)
		}
		buf := make([]byte, n)
		got, err := r.ReadAt(buf, nameOff)
		if got <= 0 {
			break
		}
		if err != nil && got < n {
			// 读到文件尾的部分字节仍是有效候选，下面按实际读到的长度截取。
		}
		buf = buf[:got]
		z := bytes.IndexByte(buf, 0)
		if z < 0 {
			// An unterminated name is malformed. Do not return a truncated
			// candidate that could accidentally match an MSYS runtime DLL.
			break
		}
		buf = buf[:z]
		if len(buf) == 0 {
			break
		}
		out = append(out, string(buf))
	}
	return out
}
