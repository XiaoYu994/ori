/*
Package buildinfo 提供进程构建版本元数据（版本号、Git 提交、构建时间、Go 版本），仅依赖标准库。
*/
package buildinfo

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
)

const (
	defaultVersion   = "dev"
	defaultUnknown   = "unknown"
	maxCommitHashLen = 12
)

// 以下变量可在编译期通过 -ldflags "-X ori/internal/platform/buildinfo.Version=..." 注入。
var (
	Version   = defaultVersion
	Commit    = ""
	BuildTime = ""
)

// Info 表示当前二进制的构建版本元数据。
type Info struct {
	Version   string
	Commit    string
	BuildTime string
	GoVersion string
	Dirty     bool
}

// String 返回便于 CLI 与启动日志展示的单行版本摘要。
func (i Info) String() string {
	version := i.Version
	if version == "" {
		version = defaultVersion
	}
	commit := i.Commit
	if commit == "" {
		commit = defaultUnknown
	}
	if i.Dirty && commit != defaultUnknown {
		commit += "-dirty"
	}
	built := i.BuildTime
	if built == "" {
		built = defaultUnknown
	}
	goVer := i.GoVersion
	if goVer == "" {
		goVer = defaultUnknown
	}
	return fmt.Sprintf("%s (commit=%s, built=%s, go=%s)", version, commit, built, goVer)
}

// Current 返回合并编译期 ldflags 与 Go 内嵌 VCS 元数据后的构建信息。
func Current() Info {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		bi = nil
	}
	return resolve(Version, Commit, BuildTime, runtime.Version(), bi)
}

func resolve(version, commit, buildTime, goVersion string, bi *debug.BuildInfo) Info {
	info := Info{
		Version:   strings.TrimSpace(version),
		Commit:    strings.TrimSpace(commit),
		BuildTime: strings.TrimSpace(buildTime),
		GoVersion: strings.TrimSpace(goVersion),
	}

	if bi != nil {
		var vcsRevision, vcsTime string
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				vcsRevision = strings.TrimSpace(s.Value)
			case "vcs.time":
				vcsTime = strings.TrimSpace(s.Value)
			case "vcs.modified":
				if s.Value == "true" {
					info.Dirty = true
				}
			}
		}
		if info.Commit == "" && vcsRevision != "" {
			info.Commit = vcsRevision
		}
		if info.BuildTime == "" && vcsTime != "" {
			info.BuildTime = vcsTime
		}
		if info.GoVersion == "" {
			info.GoVersion = strings.TrimSpace(bi.GoVersion)
		}
	}

	if info.Version == "" {
		info.Version = defaultVersion
	}
	if info.Commit == "" {
		info.Commit = defaultUnknown
	} else if info.Commit != defaultUnknown && len(info.Commit) > maxCommitHashLen {
		info.Commit = info.Commit[:maxCommitHashLen]
	}
	if info.BuildTime == "" {
		info.BuildTime = defaultUnknown
	}
	if info.GoVersion == "" {
		info.GoVersion = defaultUnknown
	}
	return info
}
