package linkcache

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"ori/internal/link"
)

func TestStoreUpdateWritesThrough(t *testing.T) {
	rdb := newTestRedis(t)
	code := newTestCode(t)
	cleanupTestKey(t, rdb, code)

	newURL := "https://example.com/new"
	next := &fakeStore{
		update: func(_ context.Context, tenantID int64, gotCode string, _ *int64, u link.Update) (*link.AdminLink, error) {
			if tenantID != 1 || gotCode != code {
				t.Errorf("Update(%d, %q), want (1, %q)", tenantID, gotCode, code)
			}
			return &link.AdminLink{
				Link:   link.Link{ID: 7, Code: code, URL: *u.URL},
				Clicks: 3,
			}, nil
		},
		get: func(context.Context, string, string) (*link.Link, error) {
			t.Error("Update must not issue an extra GetByHostCode recheck")
			return nil, link.ErrNotFound
		},
	}
	s := newTestStore(t, next, rdb)
	ctx := context.Background()

	updated, err := s.Update(ctx, 1, code, nil, link.Update{URL: &newURL})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.URL != newURL {
		t.Errorf("updated URL = %q, want %q", updated.URL, newURL)
	}
	if n := next.calls.Load(); n != 0 {
		t.Errorf("store GetByHostCode calls after Update = %d, want 0", n)
	}

	want := &link.Link{ID: 7, Code: code, URL: newURL}
	next.get = func(context.Context, string, string) (*link.Link, error) {
		t.Error("GetByHostCode fell through to the store after Update")
		return nil, link.ErrNotFound
	}
	got, err := s.GetByHostCode(ctx, "", code)
	if err != nil {
		t.Fatalf("GetByHostCode: %v", err)
	}
	if got.URL != want.URL || got.ID != want.ID {
		t.Errorf("GetByHostCode = %+v, want %+v", got, want)
	}
	if n := next.updates.Load(); n != 1 {
		t.Errorf("updates = %d, want 1", n)
	}
}

// TestStoreUpdateExpiredWritesNegative 验证只改 URL、链接原本已过期时写负缓存。
func TestStoreUpdateExpiredWritesNegative(t *testing.T) {
	rdb := newTestRedis(t)
	code := newTestCode(t)
	cleanupTestKey(t, rdb, code)
	ctx := context.Background()
	past := time.Now().Add(-time.Minute)

	next := &fakeStore{update: func(_ context.Context, _ int64, _ string, _ *int64, _ link.Update) (*link.AdminLink, error) {
		return &link.AdminLink{
			Link: link.Link{ID: 7, Code: code, URL: "https://example.com/expired", ExpiresAt: &past},
		}, nil
	}}
	s := newTestStore(t, next, rdb)
	if _, err := s.Update(ctx, 1, code, nil, link.Update{URL: ptrString("https://example.com/expired")}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	if got := rdb.Get(ctx, linkRedisKey("", code)).Val(); got != "null" {
		t.Errorf("cached value = %q, want null", got)
	}
	next.get = func(context.Context, string, string) (*link.Link, error) {
		t.Error("GetByHostCode fell through to the store after negative cache")
		return nil, link.ErrNotFound
	}
	if _, err := s.GetByHostCode(ctx, "", code); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("GetByHostCode error = %v, want ErrNotFound", err)
	}
}

/*
TestStoreDeleteWritesNegative 验证删除后无条件写负缓存，
盖掉之前的正缓存；之后的跳转直接 404。
*/
func TestStoreDeleteWritesNegative(t *testing.T) {
	rdb := newTestRedis(t)
	code := newTestCode(t)
	cleanupTestKey(t, rdb, code)
	ctx := context.Background()

	next := &fakeStore{deleteFn: func(_ context.Context, tenantID int64, gotCode string, _ *int64) (link.DeleteResult, error) {
		if tenantID != 1 || gotCode != code {
			t.Errorf("Delete(%d, %q), want (1, %q)", tenantID, gotCode, code)
		}
		return link.DeleteResult{Target: link.CacheTarget{Code: gotCode}, Cacheable: true}, nil
	}}
	s := newTestStore(t, next, rdb)

	_ = s.writeCache(ctx, linkRedisKey("", code), code, &link.Link{ID: 7, Code: code, URL: "https://example.com/old"}, writeOverwrite)
	if _, err := s.Delete(ctx, 1, code, nil); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := rdb.Get(ctx, linkRedisKey("", code)).Val(); got != "null" {
		t.Errorf("cached value = %q, want null", got)
	}
	next.get = func(context.Context, string, string) (*link.Link, error) {
		t.Error("GetByHostCode fell through to the store after delete")
		return nil, link.ErrNotFound
	}
	if _, err := s.GetByHostCode(ctx, "", code); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("GetByHostCode error = %v, want ErrNotFound", err)
	}
}

/*
TestDeleteWritesCacheWhenRequestAlreadyCanceled 覆盖提交之后的缓存写入。
数据库已经成功，请求 ctx 却已经取消。负缓存仍要写上，
否则跳转会一直命中删除前的正缓存，直到 TTL。
*/
func TestDeleteWritesCacheWhenRequestAlreadyCanceled(t *testing.T) {
	rdb := newTestRedis(t)
	code := newTestCode(t)
	cleanupTestKey(t, rdb, code)

	next := &fakeStore{deleteFn: func(_ context.Context, _ int64, gotCode string, _ *int64) (link.DeleteResult, error) {
		return link.DeleteResult{Target: link.CacheTarget{Code: gotCode}, Cacheable: true}, nil
	}}
	s := newTestStore(t, next, rdb)
	_ = s.writeCache(context.Background(), linkRedisKey("", code), code, &link.Link{
		ID: 7, Code: code, URL: "https://example.com/old",
	}, writeOverwrite)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Delete(ctx, 1, code, nil); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := rdb.Get(context.Background(), linkRedisKey("", code)).Val(); got != "null" {
		t.Errorf("cached value = %q, want null", got)
	}
	if n := testutil.ToFloat64(s.writes.WithLabelValues(writeSuccess)); n != 2 {
		t.Errorf("writes{result=success} = %v, want 2", n)
	}
}

func TestStoreRestoreRefreshesCacheByServability(t *testing.T) {
	rdb := newTestRedis(t)
	ctx := context.Background()

	t.Run("active restored link populates positive cache", func(t *testing.T) {
		code := newTestCode(t)
		cleanupTestKey(t, rdb, code)

		next := &fakeStore{restore: func(_ context.Context, tenantID int64, gotCode string, _ *int64) (*link.AdminLink, error) {
			if tenantID != 1 || gotCode != code {
				t.Errorf("Restore(%d, %q), want (1, %q)", tenantID, gotCode, code)
			}
			return &link.AdminLink{Link: link.Link{ID: 11, Code: code, URL: "https://example.com/restored", Version: 2}}, nil
		}}
		s := newTestStore(t, next, rdb)
		_ = s.writeCache(ctx, linkRedisKey("", code), code, nil, writeOverwrite)

		got, err := s.Restore(ctx, 1, code, nil)
		if err != nil {
			t.Fatalf("Restore: %v", err)
		}
		if got.Version != 2 {
			t.Errorf("Version = %d, want 2", got.Version)
		}
		raw := rdb.Get(ctx, linkRedisKey("", code)).Val()
		if raw == "" || raw == "null" {
			t.Fatalf("cached value = %q, want positive link JSON", raw)
		}
	})

	t.Run("disabled restored link keeps negative cache", func(t *testing.T) {
		code := newTestCode(t)
		cleanupTestKey(t, rdb, code)

		disabledAt := time.Now().Add(-time.Minute)
		next := &fakeStore{restore: func(context.Context, int64, string, *int64) (*link.AdminLink, error) {
			return &link.AdminLink{Link: link.Link{ID: 12, Code: code, URL: "https://example.com/off", DisabledAt: &disabledAt, Version: 2}}, nil
		}}
		s := newTestStore(t, next, rdb)
		if _, err := s.Restore(ctx, 1, code, nil); err != nil {
			t.Fatalf("Restore: %v", err)
		}
		if raw := rdb.Get(ctx, linkRedisKey("", code)).Val(); raw != "null" {
			t.Errorf("cached value = %q, want null", raw)
		}
	})
}

func TestStorePermanentDeleteWritesNegative(t *testing.T) {
	rdb := newTestRedis(t)
	code := newTestCode(t)
	cleanupTestKey(t, rdb, code)

	next := &fakeStore{permanentDelete: func(_ context.Context, tenantID int64, gotCode string, _ *int64) (link.DeleteResult, error) {
		if tenantID != 1 || gotCode != code {
			t.Errorf("PermanentDelete(%d, %q), want (1, %q)", tenantID, gotCode, code)
		}
		return link.DeleteResult{Target: link.CacheTarget{Code: gotCode}, Cacheable: true}, nil
	}}
	s := newTestStore(t, next, rdb)
	ctx := context.Background()
	_ = s.writeCache(ctx, linkRedisKey("", code), code, &link.Link{ID: 13, Code: code, URL: "https://example.com/purge"}, writeOverwrite)

	if _, err := s.PermanentDelete(ctx, 1, code, nil); err != nil {
		t.Fatalf("PermanentDelete: %v", err)
	}
	if got := rdb.Get(ctx, linkRedisKey("", code)).Val(); got != "null" {
		t.Errorf("cached value = %q, want null", got)
	}
}

/*
TestStoreOriginWriteDoesNotOverwriteNewValue 固定并发写与回源的交错语义：
在途回源读到旧值，修改提交后已经无条件覆盖缓存，旧回源的 SET NX 必须失败，
不能把新值盖回去。
*/
func TestStoreOriginWriteDoesNotOverwriteNewValue(t *testing.T) {
	rdb := newTestRedis(t)
	code := newTestCode(t)
	cleanupTestKey(t, rdb, code)
	ctx := context.Background()
	key := linkRedisKey("", code)

	s := newTestStore(t, &fakeStore{}, rdb)
	newLink := &link.Link{ID: 7, Code: code, URL: "https://example.com/new"}
	stale := &link.Link{ID: 7, Code: code, URL: "https://example.com/old"}

	_ = s.writeCache(ctx, key, code, newLink, writeOverwrite)
	_ = s.writeCache(ctx, key, code, stale, writeNX)

	data, err := rdb.Get(ctx, key).Bytes()
	if err != nil {
		t.Fatalf("get cached value: %v", err)
	}
	var cached *link.Link
	if err := json.Unmarshal(data, &cached); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if cached == nil || cached.URL != newLink.URL {
		t.Errorf("cached = %+v, want new URL %q", cached, newLink.URL)
	}
	if got := testutil.ToFloat64(s.writes.WithLabelValues(writeSkipped)); got != 1 {
		t.Errorf("writes{result=skipped} = %v, want 1", got)
	}
}

/*
TestStoreGetByCodeUnservableCacheEntry 命中带停用或封禁信息的正缓存时，
按找不到处理并删掉 key，防止写缓存的地方漏判。
*/
func TestStoreGetByCodeUnservableCacheEntry(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Minute)
	tests := []struct {
		name  string
		state func(l *link.Link)
	}{
		{"expired", func(l *link.Link) { l.ExpiresAt = &past }},
		{"disabled", func(l *link.Link) { l.DisabledAt = &past }},
		{"banned", func(l *link.Link) {
			l.Ban = &link.Ban{At: now, Reason: link.BanReasonPhishing, Source: link.BanSourceOperator}
		}},
		{"disabled and banned", func(l *link.Link) {
			l.DisabledAt = &past
			l.Ban = &link.Ban{At: now, Reason: link.BanReasonSpam, Source: link.BanSourceRisk}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rdb := newTestRedis(t)
			code := newTestCode(t)
			cleanupTestKey(t, rdb, code)
			ctx := context.Background()

			cached := &link.Link{ID: 7, Code: code, URL: "https://example.com/unservable"}
			tt.state(cached)
			body, err := json.Marshal(cached)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if err := rdb.Set(ctx, linkRedisKey("", code), body, time.Hour).Err(); err != nil {
				t.Fatalf("set cache: %v", err)
			}

			next := &fakeStore{get: func(context.Context, string, string) (*link.Link, error) {
				t.Error("unservable cache entry fell through to the store")
				return nil, link.ErrNotFound
			}}
			s := newTestStore(t, next, rdb)
			if _, err := s.GetByHostCode(ctx, "", code); !errors.Is(err, link.ErrNotFound) {
				t.Fatalf("GetByHostCode error = %v, want ErrNotFound", err)
			}
			if n := rdb.Exists(ctx, linkRedisKey("", code)).Val(); n != 0 {
				t.Errorf("cached key still exists")
			}
		})
	}
}

// TestStoreUpdateDisabledWritesNegative 验证停用提交后写负缓存，之后的跳转直接 404。
func TestStoreUpdateDisabledWritesNegative(t *testing.T) {
	rdb := newTestRedis(t)
	code := newTestCode(t)
	cleanupTestKey(t, rdb, code)
	ctx := context.Background()
	disabledAt := time.Now().Add(-time.Minute)

	next := &fakeStore{update: func(_ context.Context, _ int64, _ string, _ *int64, u link.Update) (*link.AdminLink, error) {
		if u.Disabled == nil || !*u.Disabled {
			t.Errorf("update Disabled = %v, want true", u.Disabled)
		}
		return &link.AdminLink{
			Link: link.Link{ID: 7, Code: code, URL: "https://example.com/disabled", DisabledAt: &disabledAt},
		}, nil
	}}
	s := newTestStore(t, next, rdb)
	if _, err := s.Update(ctx, 1, code, nil, link.Update{Disabled: ptrBool(true)}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	if got := rdb.Get(ctx, linkRedisKey("", code)).Val(); got != "null" {
		t.Errorf("cached value = %q, want null", got)
	}
	next.get = func(context.Context, string, string) (*link.Link, error) {
		t.Error("GetByHostCode fell through to the store after negative cache")
		return nil, link.ErrNotFound
	}
	if _, err := s.GetByHostCode(ctx, "", code); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("GetByHostCode error = %v, want ErrNotFound", err)
	}
}

// TestStoreUpdateEnabledWritesPositive 验证启用提交后写新的正缓存，之后直接跳转新值。
func TestStoreUpdateEnabledWritesPositive(t *testing.T) {
	rdb := newTestRedis(t)
	code := newTestCode(t)
	cleanupTestKey(t, rdb, code)
	ctx := context.Background()

	next := &fakeStore{
		update: func(_ context.Context, _ int64, _ string, _ *int64, u link.Update) (*link.AdminLink, error) {
			if u.Disabled == nil || *u.Disabled {
				t.Errorf("update Disabled = %v, want false", u.Disabled)
			}
			return &link.AdminLink{
				Link: link.Link{ID: 7, Code: code, URL: "https://example.com/enabled"},
			}, nil
		},
		get: func(context.Context, string, string) (*link.Link, error) {
			t.Error("Update must not issue an extra GetByHostCode recheck")
			return nil, link.ErrNotFound
		},
	}
	s := newTestStore(t, next, rdb)
	if _, err := s.Update(ctx, 1, code, nil, link.Update{Disabled: ptrBool(false)}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if n := next.calls.Load(); n != 0 {
		t.Errorf("store GetByHostCode calls after Update = %d, want 0", n)
	}

	next.get = func(context.Context, string, string) (*link.Link, error) {
		t.Error("GetByHostCode fell through to the store after positive cache write")
		return nil, link.ErrNotFound
	}
	got, err := s.GetByHostCode(ctx, "", code)
	if err != nil {
		t.Fatalf("GetByHostCode: %v", err)
	}
	if got.URL != "https://example.com/enabled" {
		t.Errorf("GetByHostCode URL = %q, want enabled URL", got.URL)
	}
}

func ptrString(s string) *string { return &s }

func ptrBool(v bool) *bool { return &v }

/*
TestStoreBanWritesNegative 封禁提交后无条件写负缓存，
之后的跳转直接命中负缓存，不再回源。
*/
func TestStoreBanWritesNegative(t *testing.T) {
	rdb := newTestRedis(t)
	code := newTestCode(t)
	cleanupTestKey(t, rdb, code)
	ctx := context.Background()

	banned := &link.Link{
		ID: 7, Code: code, URL: "https://example.com/ban",
		Ban: &link.Ban{
			At:     time.Now().UTC().Truncate(time.Second),
			Reason: link.BanReasonPhishing,
			Source: link.BanSourceOperator,
		},
	}
	next := &fakeStore{ban: func(_ context.Context, gotHost, gotCode string, reason link.BanReason, source link.BanSource) (*link.Link, error) {
		if gotHost != "" || gotCode != code || reason != link.BanReasonPhishing || source != link.BanSourceOperator {
			t.Errorf("Ban(%q, %q, %q, %q), want (\"\", %q, phishing, operator)", gotHost, gotCode, reason, source, code)
		}
		return banned, nil
	}}
	s := newTestStore(t, next, rdb)

	got, err := s.Ban(ctx, "", code, link.BanReasonPhishing, link.BanSourceOperator)
	if err != nil {
		t.Fatalf("Ban: %v", err)
	}
	if got != banned {
		t.Fatalf("Ban link = %+v, want %+v", got, banned)
	}
	if value := rdb.Get(ctx, linkRedisKey("", code)).Val(); value != "null" {
		t.Errorf("cached value = %q, want null", value)
	}
	if n := testutil.ToFloat64(s.writes.WithLabelValues(writeSuccess)); n != 1 {
		t.Errorf("writes{result=%q} = %v, want 1", writeSuccess, n)
	}

	next.get = func(context.Context, string, string) (*link.Link, error) {
		t.Error("GetByHostCode fell through to the store after ban")
		return nil, link.ErrNotFound
	}
	if _, err := s.GetByHostCode(ctx, "", code); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("GetByHostCode error = %v, want ErrNotFound", err)
	}
}

// TestStoreUnbanWritesCachedState 解封后按 Servable 写正缓存；仍然停用或已过期的写负缓存。
func TestStoreUnbanWritesCachedState(t *testing.T) {
	past := time.Now().Add(-time.Minute)
	tests := []struct {
		name         string
		state        func(l *link.Link)
		wantNegative bool
	}{
		{name: "active"},
		{name: "still disabled", state: func(l *link.Link) { l.DisabledAt = &past }, wantNegative: true},
		{name: "expired", state: func(l *link.Link) { l.ExpiresAt = &past }, wantNegative: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rdb := newTestRedis(t)
			code := newTestCode(t)
			cleanupTestKey(t, rdb, code)
			ctx := context.Background()

			unbanned := &link.Link{ID: 7, Code: code, URL: "https://example.com/unbanned"}
			if tt.state != nil {
				tt.state(unbanned)
			}
			next := &fakeStore{
				unban: func(_ context.Context, gotHost, gotCode string) (*link.Link, error) {
					if gotHost != "" || gotCode != code {
						t.Errorf("Unban(%q, %q), want (\"\", %q)", gotHost, gotCode, code)
					}
					return unbanned, nil
				},
				get: func(context.Context, string, string) (*link.Link, error) {
					t.Error("Unban must not issue an extra GetByHostCode recheck")
					return nil, link.ErrNotFound
				},
			}
			s := newTestStore(t, next, rdb)
			_ = s.writeCache(ctx, linkRedisKey("", code), code, &link.Link{
				ID: 7, Code: code, URL: "https://example.com/old",
			}, writeOverwrite)

			got, err := s.Unban(ctx, "", code)
			if err != nil {
				t.Fatalf("Unban: %v", err)
			}
			if n := next.calls.Load(); n != 0 {
				t.Errorf("store GetByHostCode calls after Unban = %d, want 0", n)
			}
			if got != unbanned {
				t.Fatalf("Unban link = %+v, want %+v", got, unbanned)
			}

			if tt.wantNegative {
				if value := rdb.Get(ctx, linkRedisKey("", code)).Val(); value != "null" {
					t.Errorf("cached value = %q, want null", value)
				}
			} else {
				data, err := rdb.Get(ctx, linkRedisKey("", code)).Bytes()
				if err != nil {
					t.Fatalf("get cached value: %v", err)
				}
				var cached *link.Link
				if err := json.Unmarshal(data, &cached); err != nil {
					t.Fatalf("decode cached value: %v", err)
				}
				if cached == nil || cached.URL != unbanned.URL {
					t.Errorf("cached value = %+v, want URL %q", cached, unbanned.URL)
				}
			}

			next.get = func(context.Context, string, string) (*link.Link, error) {
				t.Error("GetByHostCode fell through to the store after unban")
				return nil, link.ErrNotFound
			}
			got, err = s.GetByHostCode(ctx, "", code)
			if tt.wantNegative {
				if !errors.Is(err, link.ErrNotFound) {
					t.Errorf("GetByHostCode error = %v, want ErrNotFound", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("GetByHostCode: %v", err)
			}
			if got.URL != unbanned.URL {
				t.Errorf("GetByHostCode URL = %q, want %q", got.URL, unbanned.URL)
			}
		})
	}
}

/*
TestStoreBanReportsCacheFailure 验证 Redis 不可用时 Ban 返回 ErrNotUpdated，
同时返回数据库行的 Link；下游封禁已经执行，重跑只是再写一次缓存。
*/
func TestStoreBanReportsCacheFailure(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	_ = rdb.Close()

	banned := &link.Link{ID: 7, Code: "down", URL: "https://example.com/ban"}
	next := &fakeStore{ban: func(context.Context, string, string, link.BanReason, link.BanSource) (*link.Link, error) {
		return banned, nil
	}}
	s := newTestStore(t, next, rdb)

	got, err := s.Ban(context.Background(), "", "down", link.BanReasonSpam, link.BanSourceOperator)
	if !errors.Is(err, ErrNotUpdated) {
		t.Fatalf("Ban error = %v, want ErrNotUpdated", err)
	}
	if got != banned {
		t.Fatalf("Ban link = %+v, want %+v", got, banned)
	}
	if n := next.bans.Load(); n != 1 {
		t.Errorf("store Ban calls = %d, want 1", n)
	}
	if n := testutil.ToFloat64(s.writes.WithLabelValues(writeError)); n != 1 {
		t.Errorf("writes{result=%q} = %v, want 1", writeError, n)
	}
}

// TestStoreBanRetryAfterRedisRecovers Redis 恢复后重跑同一条命令，负缓存写上。
func TestStoreBanRetryAfterRedisRecovers(t *testing.T) {
	rdb := newTestRedis(t)
	code := newTestCode(t)
	cleanupTestKey(t, rdb, code)
	ctx := context.Background()

	banned := &link.Link{ID: 7, Code: code, URL: "https://example.com/ban"}
	next := &fakeStore{ban: func(context.Context, string, string, link.BanReason, link.BanSource) (*link.Link, error) {
		return banned, nil
	}}

	down := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	_ = down.Close()
	if _, err := newTestStore(t, next, down).Ban(ctx, "", code, link.BanReasonSpam, link.BanSourceOperator); !errors.Is(err, ErrNotUpdated) {
		t.Fatalf("Ban with Redis down error = %v, want ErrNotUpdated", err)
	}

	got, err := newTestStore(t, next, rdb).Ban(ctx, "", code, link.BanReasonSpam, link.BanSourceOperator)
	if err != nil {
		t.Fatalf("Ban after Redis recovered: %v", err)
	}
	if got != banned {
		t.Fatalf("Ban link = %+v, want %+v", got, banned)
	}
	if value := rdb.Get(ctx, linkRedisKey("", code)).Val(); value != "null" {
		t.Errorf("cached value = %q, want null", value)
	}
	if n := next.bans.Load(); n != 2 {
		t.Errorf("store Ban calls = %d, want 2", n)
	}
}

// TestStoreBanAndUnbanReturnDownstreamNotFound 下游 ErrNotFound 原样返回，缓存不动。
func TestStoreBanAndUnbanReturnDownstreamNotFound(t *testing.T) {
	rdb := newTestRedis(t)
	code := newTestCode(t)
	cleanupTestKey(t, rdb, code)
	ctx := context.Background()

	tests := []struct {
		name string
		next *fakeStore
		call func(*Store) (*link.Link, error)
	}{
		{
			name: "ban",
			next: &fakeStore{ban: func(context.Context, string, string, link.BanReason, link.BanSource) (*link.Link, error) {
				return nil, link.ErrNotFound
			}},
			call: func(s *Store) (*link.Link, error) {
				return s.Ban(ctx, "", code, link.BanReasonSpam, link.BanSourceOperator)
			},
		},
		{
			name: "unban",
			next: &fakeStore{unban: func(context.Context, string, string) (*link.Link, error) {
				return nil, link.ErrNotFound
			}},
			call: func(s *Store) (*link.Link, error) {
				return s.Unban(ctx, "", code)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t, tt.next, rdb)
			got, err := tt.call(s)
			if !errors.Is(err, link.ErrNotFound) {
				t.Fatalf("%s error = %v, want ErrNotFound", tt.name, err)
			}
			if got != nil {
				t.Fatalf("%s link = %+v, want nil", tt.name, got)
			}
			if n := rdb.Exists(ctx, linkRedisKey("", code)).Val(); n != 0 {
				t.Errorf("%s wrote a cache key on downstream error", tt.name)
			}
			if n := testutil.ToFloat64(s.writes.WithLabelValues(writeSuccess)); n != 0 {
				t.Errorf("%s writes{result=%q} = %v, want 0", tt.name, writeSuccess, n)
			}
		})
	}
}

// TestStoreUnbanReportsCacheFailure 验证 Redis 不可用时 Unban 返回 ErrNotUpdated，同时不触发多余查库。
func TestStoreUnbanReportsCacheFailure(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	_ = rdb.Close()

	unbanned := &link.Link{ID: 7, Code: "down", URL: "https://example.com/unban"}
	next := &fakeStore{
		unban: func(context.Context, string, string) (*link.Link, error) {
			return unbanned, nil
		},
		get: func(context.Context, string, string) (*link.Link, error) {
			t.Error("Unban must not issue an extra GetByHostCode recheck")
			return nil, link.ErrNotFound
		},
	}
	s := newTestStore(t, next, rdb)

	got, err := s.Unban(context.Background(), "", "down")
	if !errors.Is(err, ErrNotUpdated) {
		t.Fatalf("Unban error = %v, want ErrNotUpdated", err)
	}
	if got != unbanned {
		t.Fatalf("Unban link = %+v, want %+v", got, unbanned)
	}
	if n := next.calls.Load(); n != 0 {
		t.Errorf("store GetByHostCode calls = %d, want 0", n)
	}
	if n := testutil.ToFloat64(s.writes.WithLabelValues(writeError)); n != 1 {
		t.Errorf("writes{result=%q} = %v, want 1", writeError, n)
	}
}

func TestStoreBanIfURLCacheBehavior(t *testing.T) {
	t.Run("writes negative cache on ban", func(t *testing.T) {
		rdb := newTestRedis(t)
		code := newTestCode(t)
		cleanupTestKey(t, rdb, code)
		ctx := context.Background()

		banned := &link.Link{
			ID: 7, Code: code, URL: "https://evil.example/phish",
			Ban: &link.Ban{At: time.Now().UTC(), Reason: link.BanReasonPhishing, Source: link.BanSourceRisk},
		}
		next := &fakeStore{
			banIfURL: func(_ context.Context, gotID int64, gotURL string, reason link.BanReason, source link.BanSource) (*link.Link, error) {
				if gotID != 7 || gotURL != banned.URL || reason != link.BanReasonPhishing || source != link.BanSourceRisk {
					t.Errorf("BanIfURL(%d, %q, %q, %q)", gotID, gotURL, reason, source)
				}
				return banned, nil
			},
		}
		s := newTestStore(t, next, rdb)
		if _, err := s.BanIfURL(ctx, 7, banned.URL, link.BanReasonPhishing, link.BanSourceRisk); err != nil {
			t.Fatalf("BanIfURL: %v", err)
		}
		if value := rdb.Get(ctx, linkRedisKey("", code)).Val(); value != "null" {
			t.Errorf("cached value = %q, want null", value)
		}
	})

	t.Run("leaves cache untouched on ErrURLChanged", func(t *testing.T) {
		rdb := newTestRedis(t)
		code := newTestCode(t)
		cleanupTestKey(t, rdb, code)
		ctx := context.Background()

		next := &fakeStore{
			banIfURL: func(context.Context, int64, string, link.BanReason, link.BanSource) (*link.Link, error) {
				return nil, link.ErrURLChanged
			},
		}
		s := newTestStore(t, next, rdb)
		if _, err := s.BanIfURL(ctx, 7, "https://old.example", link.BanReasonPhishing, link.BanSourceRisk); !errors.Is(err, link.ErrURLChanged) {
			t.Fatalf("BanIfURL error = %v, want ErrURLChanged", err)
		}
		if n := rdb.Exists(ctx, linkRedisKey("", code)).Val(); n != 0 {
			t.Errorf("BanIfURL wrote cache on ErrURLChanged")
		}
	})
}
