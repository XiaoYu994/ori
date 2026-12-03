/*
Package linkmem 是内存版的链接存储，只用于测试和本地开发。
它用 map 加读写锁保存链接，短码由 link.GenerateCode 随机生成或按自定义 slug 校验写入。
*/
package linkmem

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"ori/internal/link"
)

// Store 是内存版的链接存储。
type Store struct {
	mu         sync.RWMutex
	nextID     int64
	links      map[link.CacheTarget]link.Link
	domains    map[string]int64
	domainByID map[int64]string
}

// New 创建空的内存存储。
func New() *Store {
	return &Store{
		links:      make(map[link.CacheTarget]link.Link),
		domains:    make(map[string]int64),
		domainByID: make(map[int64]string),
	}
}

// RegisterVerifiedDomain 为内存存储登记一个已验证自定义域名（供单测使用）。
func (s *Store) RegisterVerifiedDomain(domainID int64, host string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.domains[host] = domainID
	s.domainByID[domainID] = host
}

/*
Create 分配 ID、生成随机短码（或校验自定义短码）、设置创建时间，然后把链接存进 map。
它直接修改传入的 l，调用方在返回后可以读到生成的 Code。
*/
func (s *Store) Create(ctx context.Context, l *link.Link) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	host := l.DomainHost
	if l.DomainID != nil {
		registeredHost, ok := s.domainByID[*l.DomainID]
		if ok {
			host = registeredHost
			l.DomainHost = registeredHost
		} else if host == "" {
			return link.ErrDomainNotFound
		}
	}

	if l.Code != "" {
		slug, err := link.ValidateCustomSlug(l.Code)
		if err != nil {
			return err
		}
		if _, exists := s.links[link.CacheTarget{Host: host, Code: slug}]; exists {
			return link.ErrCodeConflict
		}
		l.Code = slug
	} else {
		for {
			code, err := link.GenerateCode()
			if err != nil {
				return fmt.Errorf("generate code: %w", err)
			}
			// 短码是随机的，可能碰撞；同域名作用域内已存在就重新生成。
			if _, exists := s.links[link.CacheTarget{Host: host, Code: code}]; exists {
				continue
			}
			l.Code = code
			break
		}
	}

	s.nextID++
	l.ID = s.nextID
	l.CreatedAt = time.Now().UTC()
	if l.Version <= 0 {
		l.Version = 1
	}

	/*
		map 的值是 Link 而不是指针。ExpiresAt 等指针字段还要再复制一份，
		否则调用方改指针会改到存储里的数据。
	*/
	s.links[link.CacheTarget{Host: host, Code: l.Code}] = copyLink(*l)
	return nil
}

/*
GetByHostCode 按域名（空串为默认平台域）和短码查找链接。
找不到、未验证域名、已过期、已停用、已封禁或已移入回收站都返回 link.ErrNotFound。
返回的 Link 是副本，调用方修改它不会影响存储里的数据。
*/
func (s *Store) GetByHostCode(ctx context.Context, host, code string) (*link.Link, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	if host != "" {
		if _, ok := s.domains[host]; !ok {
			return nil, link.ErrNotFound
		}
	}
	l, ok := s.links[link.CacheTarget{Host: host, Code: code}]
	if !ok || !l.Servable(time.Now()) {
		return nil, link.ErrNotFound
	}
	l = copyLink(l)
	return &l, nil
}

// IsVerifiedDomain 报告自定义域名是否在内存中已登记为已验证。
func (s *Store) IsVerifiedDomain(ctx context.Context, host string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if host == "" {
		return false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.domains[host]
	return ok, nil
}

// copyLink 复制链接，并让指针字段各指向一块新的内存。
func copyLink(l link.Link) link.Link {
	if l.DomainID != nil {
		did := *l.DomainID
		l.DomainID = &did
	}
	if l.CreatedBy != nil {
		uid := *l.CreatedBy
		l.CreatedBy = &uid
	}
	if l.ExpiresAt != nil {
		t := *l.ExpiresAt
		l.ExpiresAt = &t
	}
	if l.DisabledAt != nil {
		t := *l.DisabledAt
		l.DisabledAt = &t
	}
	if l.DeletedAt != nil {
		t := *l.DeletedAt
		l.DeletedAt = &t
	}
	if l.Ban != nil {
		ban := *l.Ban
		l.Ban = &ban
	}
	l.TagIDs = slices.Clone(l.TagIDs)
	l.Tags = slices.Clone(l.Tags)
	return l
}
