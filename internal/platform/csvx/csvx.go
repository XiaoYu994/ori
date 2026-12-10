/*
Package csvx 提供零业务依赖的 CSV 安全转义与基于 io.Pipe 的 HTTP 流式导出底座。

1. 公式注入防护（SanitizeCell / SanitizeRow）：对以 =、+、-、@、\t、\r（含前置空白）开头的值前置单引号，并剥离 NUL 字节；
2. HTTP 流式输出（StreamHTTP）：使用 io.Pipe 边生成边写出与分块 Flush，响应客户端断连与优雅关停立即取消上下文，防 OOM 与 WriteTimeout 截断。
*/
package csvx

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

const (
	defaultFilename          = "export.csv"
	defaultChunkWriteTimeout = 30 * time.Second
	defaultMaxDuration       = 5 * time.Minute
	FirstBatchTimeout        = 30 * time.Second
	pipeReadBufSize          = 32 * 1024
	csvFlushIntervalRows     = 64
)

/*
WithFirstBatchContext 为流式导出发响应头前的首包查询绑定有界超时并监听 ShutdownCh 优雅退出信号，
防止恶意宽泛查询无限挂死无超时控制面 goroutine；returned cancel 会清理监听协程防止泄漏。
*/
func WithFirstBatchContext(
	parent context.Context,
	shutdownCh <-chan struct{},
	timeout time.Duration,
) (context.Context, context.CancelFunc, func() bool) {
	if timeout <= 0 {
		timeout = FirstBatchTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	var shutdownTriggered atomic.Bool
	var wg sync.WaitGroup
	if shutdownCh != nil {
		select {
		case <-shutdownCh:
			shutdownTriggered.Store(true)
			cancel()
		default:
			wg.Go(func() {
				select {
				case <-shutdownCh:
					shutdownTriggered.Store(true)
					cancel()
				case <-ctx.Done():
				}
			})
		}
	}
	return ctx, func() {
		cancel()
		wg.Wait()
	}, shutdownTriggered.Load
}

// StreamOptions 控制 HTTP 流式 CSV 导出的文件名、表头、单块写超时、总时长上限与关停退出信号。
type StreamOptions struct {
	Filename          string
	Header            []string
	ChunkWriteTimeout time.Duration
	MaxDuration       time.Duration
	ShutdownCh        <-chan struct{}
	OnError           func(error)
}

/*
SanitizeCell 对单个 CSV 单元格做公式注入防护：
剥离 NUL 字节后，若首字符为 \t/\r 或忽略前置空白后首字符为 =/+/-/@，前置单引号 ' 防止电子表格软件当作公式执行。
*/
func SanitizeCell(s string) string {
	if strings.ContainsRune(s, '\x00') {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	if s == "" {
		return ""
	}
	if s[0] == '\t' || s[0] == '\r' {
		return "'" + s
	}
	trimmed := strings.TrimLeft(s, " \t\r\n")
	if trimmed != "" {
		switch trimmed[0] {
		case '=', '+', '-', '@':
			return "'" + s
		}
	}
	return s
}

// SanitizeRow 返回对每列执行公式注入转义后的新切片，不修改入参。
func SanitizeRow(row []string) []string {
	if row == nil {
		return nil
	}
	out := make([]string, len(row))
	for i, cell := range row {
		out[i] = SanitizeCell(cell)
	}
	return out
}

func sanitizeDownloadFilename(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		switch r {
		case '"', '\\', '/', ';':
			return -1
		default:
			return r
		}
	}, strings.TrimSpace(raw))
	if cleaned == "" {
		return defaultFilename
	}
	return cleaned
}

/*
StreamHTTP 使用 io.Pipe 将 produce 产出的 CSV 行流式写往 HTTP 响应：
1. 写响应头与 200 OK（HEAD 请求仅输出响应头）；
2. 生产者通过 emit 逐行写入（自动公式注入转义并每 64 行 Flush 推动管道）；
3. 主协程按 32 KiB 分块读取管道并利用 ResponseController.SetWriteDeadline 逐块续期写回；
4. 客户端断开、写超时、MaxDuration 到期或 ShutdownCh 关闭均立即取消 streamCtx 终止下游数据库查询并等待生产者退出。
*/
func StreamHTTP(
	w http.ResponseWriter,
	r *http.Request,
	opts StreamOptions,
	produce func(ctx context.Context, emit func(row []string) error) error,
) {
	if r.Context().Err() != nil {
		return
	}

	chunkWriteTimeout := opts.ChunkWriteTimeout
	if chunkWriteTimeout <= 0 {
		chunkWriteTimeout = defaultChunkWriteTimeout
	}
	maxDuration := opts.MaxDuration
	if maxDuration <= 0 {
		maxDuration = defaultMaxDuration
	}
	filename := sanitizeDownloadFilename(opts.Filename)

	// LIFO：确保返回前先 cancel() 通知 watcher 与生产者，再 wg.Wait() 收敛全部后台协程。
	var wg sync.WaitGroup
	defer wg.Wait()

	streamCtx, cancel := context.WithTimeout(r.Context(), maxDuration)
	defer cancel()

	rc := http.NewResponseController(w)
	if chunkWriteTimeout > 0 {
		_ = rc.SetWriteDeadline(time.Now().Add(chunkWriteTimeout))
	}

	// 与 shutdown watcher 串行化写截止时间更新：避免主协程刚从管道读出分块后，
	// 用 now+chunkWriteTimeout 覆盖 watcher 刚拉到 now 的停机截止时间。
	var deadlineMu sync.Mutex
	setChunkWriteDeadline := func(timeout time.Duration) error {
		deadlineMu.Lock()
		defer deadlineMu.Unlock()
		if err := streamCtx.Err(); err != nil {
			return err
		}
		if timeout <= 0 {
			return nil
		}
		if err := rc.SetWriteDeadline(time.Now().Add(timeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		return nil
	}

	if opts.ShutdownCh != nil {
		wg.Go(func() {
			select {
			case <-opts.ShutdownCh:
				deadlineMu.Lock()
				cancel()
				// 进程优雅关停时立即把写截止拉到现在，唤醒卡在慢客户端 w.Write/Flush 上的主协程。
				_ = rc.SetWriteDeadline(time.Now())
				deadlineMu.Unlock()
			case <-streamCtx.Done():
			}
		})
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	if r.Method == http.MethodHead {
		return
	}

	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()

	var prodErr error
	wg.Go(func() {
		var err error
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("csv stream panic: %v\n%s", rec, debug.Stack())
			}
			prodErr = err
			_ = pw.CloseWithError(err)
		}()

		cw := csv.NewWriter(pw)
		if len(opts.Header) > 0 {
			if err = cw.Write(SanitizeRow(opts.Header)); err == nil {
				cw.Flush()
				err = cw.Error()
			}
		}
		if err == nil {
			pending := 0
			emit := func(row []string) error {
				if ctxErr := streamCtx.Err(); ctxErr != nil {
					return ctxErr
				}
				if wErr := cw.Write(SanitizeRow(row)); wErr != nil {
					return wErr
				}
				pending++
				if pending >= csvFlushIntervalRows {
					pending = 0
					cw.Flush()
					if fErr := cw.Error(); fErr != nil {
						return fErr
					}
				}
				return nil
			}
			if produce != nil {
				err = produce(streamCtx, emit)
			}
		}
		cw.Flush()
		if cwErr := cw.Error(); err == nil && cwErr != nil {
			err = cwErr
		}
	})

	buf := make([]byte, pipeReadBufSize)
	var writeErr error
	for {
		n, readErr := pr.Read(buf)
		if n > 0 {
			if err := writeHTTPChunk(rc, w, setChunkWriteDeadline, chunkWriteTimeout, buf[:n]); err != nil {
				writeErr = err
				cancel()
				_ = pr.CloseWithError(err)
				break
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				cancel()
			}
			break
		}
	}
	if writeErr == nil && chunkWriteTimeout > 0 {
		if err := setChunkWriteDeadline(chunkWriteTimeout); err != nil {
			writeErr = err
		}
	}

	cancel()
	wg.Wait()

	if opts.OnError != nil {
		if prodErr != nil && !errors.Is(prodErr, context.Canceled) && !errors.Is(prodErr, io.ErrClosedPipe) {
			opts.OnError(prodErr)
		} else if prodErr == nil && writeErr != nil && !errors.Is(writeErr, context.Canceled) {
			opts.OnError(writeErr)
		}
	}

	// 流式中途发生错误或被提前打断时绝不让 net/http 正常收尾发送 HTTP 200 EOF 终结块，
	// 直接 panic(http.ErrAbortHandler) 切断底层连接或发送 RST_STREAM，防客户端误把半截 CSV 当完整文件。
	if writeErr != nil || prodErr != nil {
		panic(http.ErrAbortHandler)
	}
}

func writeHTTPChunk(
	rc *http.ResponseController,
	w http.ResponseWriter,
	setWriteDeadline func(time.Duration) error,
	timeout time.Duration,
	p []byte,
) error {
	if err := setWriteDeadline(timeout); err != nil {
		return err
	}
	if _, err := w.Write(p); err != nil {
		return err
	}
	if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}
