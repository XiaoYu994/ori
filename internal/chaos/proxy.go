/*
Package chaos 提供仅用于测试与本地故障演练的可控 TCP 慢依赖代理。

该包仅依赖 Go 标准库，且由 Makefile arch-check 禁止任何 cmd/* 生产入口引入，
用于在不断开连接的前提下精确模拟 Redis/PostgreSQL 响应卡顿与半开黑洞。
*/
package chaos

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// DelayProxy 是一个可在线调整上游回包延迟的本地 TCP 代理。
type DelayProxy struct {
	ln           net.Listener
	targetAddr   string
	delayNs      atomic.Int64
	dropResponse atomic.Bool
	activeConns  atomic.Int64
	closed       atomic.Bool
	rootCtx      context.Context
	rootCancel   context.CancelFunc

	mu    sync.Mutex
	conns map[net.Conn]struct{}
	wg    sync.WaitGroup
}

// NewDelayProxy 监听本地回环随机端口并转发至 targetAddr。
func NewDelayProxy(targetAddr string) (*DelayProxy, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	rootCtx, rootCancel := context.WithCancel(context.Background())
	p := &DelayProxy{
		ln:         ln,
		targetAddr: targetAddr,
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
		conns:      make(map[net.Conn]struct{}),
	}
	p.wg.Go(p.acceptLoop)
	return p, nil
}

// Addr 返回代理监听的 host:port。
func (p *DelayProxy) Addr() string {
	return p.ln.Addr().String()
}

// SetDelay 动态设置每次读取到上游响应帧时注入的延迟（<=0 表示立即转发）。
func (p *DelayProxy) SetDelay(d time.Duration) {
	p.delayNs.Store(max(int64(d), 0))
}

// Delay 返回当前配置的响应延迟。
func (p *DelayProxy) Delay() time.Duration {
	return time.Duration(p.delayNs.Load())
}

// SetDropResponse 控制是否挂起上游响应（模拟连接仍通但服务端长期不回包的黑洞故障）。
func (p *DelayProxy) SetDropResponse(drop bool) {
	p.dropResponse.Store(drop)
}

// ActiveConns 返回当前仍处于转发中的连接对数量。
func (p *DelayProxy) ActiveConns() int64 {
	return p.activeConns.Load()
}

// Close 停止接受新连接、关闭全部在途连接并等待转发协程退出。
func (p *DelayProxy) Close() error {
	if !p.closed.CompareAndSwap(false, true) {
		return nil
	}
	p.rootCancel()
	err := p.ln.Close()

	p.mu.Lock()
	for c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()

	p.wg.Wait()
	return err
}

func (p *DelayProxy) trackConn(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() {
		return false
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *DelayProxy) untrackConn(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
	_ = c.Close()
}

func (p *DelayProxy) acceptLoop() {
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			return
		}
		if !p.trackConn(conn) {
			_ = conn.Close()
			return
		}
		p.wg.Go(func() {
			p.handleConn(conn)
		})
	}
}

func (p *DelayProxy) handleConn(clientConn net.Conn) {
	p.activeConns.Add(1)
	defer func() {
		p.untrackConn(clientConn)
		p.activeConns.Add(-1)
	}()

	dialCtx, cancelDial := context.WithTimeout(p.rootCtx, 2*time.Second)
	upstreamConn, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", p.targetAddr)
	cancelDial()
	if err != nil {
		return
	}
	if !p.trackConn(upstreamConn) {
		_ = upstreamConn.Close()
		return
	}
	defer p.untrackConn(upstreamConn)

	var pairWG sync.WaitGroup
	pairWG.Go(func() {
		_, _ = io.Copy(upstreamConn, clientConn)
		closeWrite(upstreamConn)
	})
	pairWG.Go(func() {
		p.pumpUpstreamWithDelay(clientConn, upstreamConn)
		closeWrite(clientConn)
	})
	pairWG.Wait()
}

func (p *DelayProxy) pumpUpstreamWithDelay(clientConn, upstreamConn net.Conn) {
	buf := make([]byte, 32*1024)
	for {
		n, readErr := upstreamConn.Read(buf)
		if n > 0 {
			if p.dropResponse.Load() {
				<-p.rootCtx.Done()
				return
			}
			if d := p.Delay(); d > 0 {
				timer := time.NewTimer(d)
				select {
				case <-timer.C:
				case <-p.rootCtx.Done():
					timer.Stop()
					return
				}
			}
			if writeErr := writeAll(clientConn, buf[:n]); writeErr != nil {
				return
			}
		}
		if readErr != nil {
			return
		}
	}
}

func writeAll(dst net.Conn, data []byte) error {
	for len(data) > 0 {
		n, err := dst.Write(data)
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func closeWrite(c net.Conn) {
	if tcp, ok := c.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
		return
	}
	_ = c.Close()
}
