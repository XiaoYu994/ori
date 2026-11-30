package redirector

import (
	"fmt"
	"net/netip"
	"sync"

	"github.com/oschwald/maxminddb-golang/v2"

	"ori/internal/analytics/click"
)

// CountryLookup 按客户端 IP 解析两位 ISO 国家/地区码；未命中或无配置返回 click.CountryUnknown。
type CountryLookup interface {
	LookupCountry(ip string) string
}

// MMDBCountryResolver 基于本地 MaxMind DB（GeoLite2-Country / DB-IP Country）只读内存映射提供零网络 I/O 的国家解析。
type MMDBCountryResolver struct {
	mu     sync.RWMutex
	reader *maxminddb.Reader
}

type mmdbCountryRecord struct {
	Country struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"country"`
	RegisteredCountry struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"registered_country"`
}

/*
OpenCountryMMDB 在启动阶段打开并校验本地离线 MMDB 文件。
文件缺失、不可读或结构损坏时立即返回错误以便启动期 fail-fast，避免线上静默全为 unknown。
*/
func OpenCountryMMDB(path string) (*MMDBCountryResolver, error) {
	reader, err := maxminddb.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open geoip mmdb %q: %w", path, err)
	}
	var probe mmdbCountryRecord
	if err := reader.Lookup(netip.AddrFrom4([4]byte{1, 1, 1, 1})).Decode(&probe); err != nil {
		_ = reader.Close()
		return nil, fmt.Errorf("validate geoip mmdb %q: %w", path, err)
	}
	return &MMDBCountryResolver{reader: reader}, nil
}

// LookupCountry 线程安全地查询公网 IP 对应的两位大写国家/地区码；私网、回环及未命中地址返回 click.CountryUnknown。
func (r *MMDBCountryResolver) LookupCountry(ip string) string {
	if r == nil || ip == "" {
		return click.CountryUnknown
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return click.CountryUnknown
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return click.CountryUnknown
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.reader == nil {
		return click.CountryUnknown
	}
	var rec mmdbCountryRecord
	if err := r.reader.Lookup(addr).Decode(&rec); err != nil {
		return click.CountryUnknown
	}
	if code := click.NormalizeCountry(rec.Country.ISOCode); code != click.CountryUnknown {
		return code
	}
	return click.NormalizeCountry(rec.RegisteredCountry.ISOCode)
}

// Close 释放 MMDB 内存映射资源，允许与并发 LookupCountry 调用重叠且可幂等重复关闭。
func (r *MMDBCountryResolver) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	reader := r.reader
	r.reader = nil
	r.mu.Unlock()
	if reader == nil {
		return nil
	}
	return reader.Close()
}
