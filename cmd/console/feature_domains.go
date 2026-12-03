package main

import (
	"errors"
	"log/slog"

	"ori/internal/link/domainjob"
	"ori/internal/platform/events"
	"ori/internal/platform/job"
)

/*
domainVerifyWorkerModule 注册 domain.verify DNS TXT 异步验证处理器，
校验完成后自动失效跳转端域名验证缓存并向前端 SSE 推送状态变更。
*/
type domainVerifyWorkerModule struct {
	store    domainjob.DomainVerifyStore
	cache    domainjob.DomainCacheInvalidator
	events   events.Publisher
	resolver domainjob.TXTResolver
	logger   *slog.Logger
}

func (m domainVerifyWorkerModule) Name() string { return "domains" }

func (m domainVerifyWorkerModule) RegisterWorker(r WorkerRegistrar) error {
	if m.store == nil {
		return errors.New("domain verify store is nil")
	}
	r.Handle(job.KindDomainVerify, domainjob.NewHandler(domainjob.Options{
		Store:    m.store,
		Resolver: m.resolver,
		Cache:    m.cache,
		Events:   m.events,
		Logger:   m.logger,
	}))
	return nil
}
