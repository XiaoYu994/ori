package main

import (
	"io"
	"strings"
)

type serveCLIOptions struct {
	configPath     string
	allowTestHosts []string
}

type workerCLIOptions struct {
	configPath     string
	allowTestHosts []string
}

func parseServeArgs(args []string, stderr io.Writer) (serveCLIOptions, bool, error) {
	cfgPath, hosts, ok, err := parseServerCLIArgs("serve", "仅测试/冒烟使用：允许注册指定的回环 host:port 作为 Webhook 或短信网关目标", args, stderr)
	if !ok {
		return serveCLIOptions{}, false, err
	}
	return serveCLIOptions{configPath: cfgPath, allowTestHosts: hosts}, true, nil
}

func parseWorkerArgs(args []string, stderr io.Writer) (workerCLIOptions, bool, error) {
	cfgPath, hosts, ok, err := parseServerCLIArgs("worker", "仅测试/冒烟使用：放行指定的回环 host:port 供本地风控或 Webhook 联调", args, stderr)
	if !ok {
		return workerCLIOptions{}, false, err
	}
	return workerCLIOptions{configPath: cfgPath, allowTestHosts: hosts}, true, nil
}

func parseServerCLIArgs(name, allowHostUsage string, args []string, stderr io.Writer) (string, []string, bool, error) {
	fs := newFlagSet(name, stderr)
	configFlag := fs.String("config", "", "YAML 配置文件路径（覆盖 ORI_CONFIG）")
	hosts := registerAllowTestHostFlag(fs, allowHostUsage)
	ok, err := parseFlags(fs, args, stderr)
	if !ok {
		return "", nil, false, err
	}
	validHosts, err := validateAllowTestHosts(*hosts)
	if err != nil {
		return "", nil, false, err
	}
	return strings.TrimSpace(*configFlag), validHosts, true, nil
}
