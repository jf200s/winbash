package main

import (
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"

	"winbash/internal/gitroot"
	"winbash/internal/ipc"
	"winbash/internal/pwsh"
)

// Version 可由构建时 -ldflags "-X main.Version=..." 覆盖；未设置时使用模块版本或 devel。
var Version = ""

const capabilitiesSchema = 2

const shortHelpText = `用法:
  winbash [flags] -c 'bash 脚本' [参数...]
  winbash [flags] 命令 [参数...]
  winbash --version | --help | --capabilities [--json]
  winbash --status-json
  winbash --serve | --stop | --status | --status-json | --forget-session 名

常用 flags:
  -c, --script <脚本>      执行脚本; -c 后的位置参数成为 $0/$1...
  --json, -j               输出类型化 JSON
  --json-batch -c '查询'   ② 层只读查询输出单个 JSON 文档
  --batch                  stdin 读 JSON 脚本数组后顺序执行
  --fresh                  一次性会话
  --session <名>           具名持久会话
  --detach [--wait]        脱离执行 / 等待并回传退出码
  --strict-cwd             目录不可验证时不执行脚本
  --timeout <时长>         请求超时,默认 300s(0 = 不设限)
  --idle <时长>            空闲退出,默认 30m(0 = 永不)
  --endpoint <路径>        端口文件
  --version                打印版本(本地,无副作用)
  --capabilities [--json]  打印稳定的能力清单(本地,无副作用)

完整说明见 README.md
`

func programVersion() string {
	if Version != "" {
		return Version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return "devel"
}

type capabilityDependency struct {
	Name        string `json:"name"`
	RequiredFor string `json:"required_for"`
	Status      string `json:"status"`
	Path        string `json:"path,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

type capabilityReport struct {
	Schema           int                    `json:"schema"`
	Program          string                 `json:"program"`
	Version          string                 `json:"version"`
	Protocol         int                    `json:"protocol"`
	Platform         string                 `json:"platform"`
	Features         []string               `json:"features"`
	OutputModes      []string               `json:"output_modes"`
	Dependencies     []capabilityDependency `json:"dependencies"`
	NativeValidation map[string]string      `json:"native_validation"`
}

var capabilityFeatures = []string{
	"args",
	"batch",
	"batch-envelope",
	"batch-compress",
	"capabilities",
	"detach",
	"endpoint",
	"forget-session",
	"fresh",
	"help",
	"idle",
	"json",
	"json-batch",
	"prewarm-pwsh",
	"script",
	"session",
	"strict-cwd",
	"timeout",
	"version",
	"wait",
}

var capabilityOutputModes = []string{"batch", "json", "json-batch", "text"}

func currentCapabilities() capabilityReport {
	features := append([]string(nil), capabilityFeatures...)
	sort.Strings(features)
	modes := append([]string(nil), capabilityOutputModes...)
	sort.Strings(modes)
	deps := []capabilityDependency{}
	gitUsr := gitroot.Default().Resolve()
	gitDep := capabilityDependency{Name: "Git for Windows", RequiredFor: "Unix command layer", Status: "missing", Detail: "Git Bash usr\\bin not found"}
	if gitUsr != "" {
		gitDep.Status = "available"
		gitDep.Path = gitUsr
		gitDep.Detail = ""
	}
	deps = append(deps, gitDep)
	pwDep := capabilityDependency{Name: "PowerShell 7", RequiredFor: "resident Windows management layer", Status: "missing", Detail: "pwsh.exe not found in PATH or standard install locations"}
	if p, ok := pwsh.FindPwsh(); ok {
		pwDep.Status = "available"
		pwDep.Path = p
		pwDep.Detail = ""
	}
	deps = append(deps, pwDep)
	return capabilityReport{
		Schema:           capabilitiesSchema,
		Program:          "winbash",
		Version:          programVersion(),
		Protocol:         ipc.ProtoVersion,
		Platform:         runtime.GOOS + "/" + runtime.GOARCH,
		Features:         features,
		OutputModes:      modes,
		Dependencies:     deps,
		NativeValidation: map[string]string{"acceptance": "not_run", "note": "cross-compilation is not runtime proof"},
	}
}

func writeCapabilities(w io.Writer, asJSON bool) error {
	report := currentCapabilities()
	if asJSON {
		b, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return err
		}
		b = append(b, '\n')
		n, err := w.Write(b)
		if err == nil && n != len(b) {
			return io.ErrShortWrite
		}
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "winbash version=%s\n", report.Version)
	fmt.Fprintf(&b, "protocol=%d\n", report.Protocol)
	fmt.Fprintf(&b, "platform=%s\n", report.Platform)
	fmt.Fprintf(&b, "output_modes=%s\n", strings.Join(report.OutputModes, ","))
	fmt.Fprintf(&b, "features=%s\n", strings.Join(report.Features, ","))
	p := []byte(b.String())
	n, err := w.Write(p)
	if err == nil && n != len(p) {
		return io.ErrShortWrite
	}
	return err
}
