import { useId, useRef, useState } from 'react';
import {
  AlertTriangle,
  CheckCircle2,
  Download,
  FileSpreadsheet,
  Loader2,
  RefreshCw,
  Upload,
} from 'lucide-react';
import { toast } from 'sonner';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog';
import { createIdempotencyKey, getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { translateAPIError } from '@/lib/error-messages';
import { type FormError, formErrorFrom, utf8ByteLength } from '@/lib/form-helpers';
import { formatRelativeTime } from '@/lib/format';
import {
  downloadBulkImportErrorsCSV,
  type ImportJob,
  useBulkImportErrors,
  useBulkImportHistory,
  useCreateBulkImport,
} from './api';
import {
  downloadImportTemplateCSV,
  MAX_IMPORT_CSV_BYTES,
  MAX_IMPORT_CSV_ROWS,
  type ParsedCSVPreview,
  parseImportCSVPreview,
} from './csv-utils';

interface BulkImportDialogProps {
  orgId: number;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  knownTags?: ReadonlyArray<{ name: string }>;
}

const JOB_STATUS_BADGE: Record<
  ImportJob['status'],
  { label: string; variant: 'secondary' | 'warning' | 'success' | 'destructive' }
> = {
  pending: { label: '排队中', variant: 'secondary' },
  running: { label: '处理中', variant: 'warning' },
  completed: { label: '已完成', variant: 'success' },
  failed: { label: '失败', variant: 'destructive' },
};

export function BulkImportDialog({ orgId, open, onOpenChange, knownTags }: BulkImportDialogProps) {
  const readFileAsText = (file: File): Promise<string> => {
    if (typeof file.text === 'function') {
      return file.text();
    }
    return new Promise<string>((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => resolve(typeof reader.result === 'string' ? reader.result : '');
      reader.onerror = () => reject(reader.error ?? new Error('无法读取 CSV 文件'));
      reader.readAsText(file, 'utf-8');
    });
  };
  const fileInputId = useId();
  const fileInputRef = useRef<HTMLInputElement>(null);

  const [filename, setFilename] = useState('');
  const [csvText, setCsvText] = useState('');
  const [idempotencyKey, setIdempotencyKey] = useState('');
  const [preview, setPreview] = useState<ParsedCSVPreview | null>(null);
  const [parseError, setParseError] = useState<string | null>(null);
  const [submitError, setSubmitError] = useState<FormError | null>(null);
  const [dragging, setDragging] = useState(false);
  const [expandedErrorJobId, setExpandedErrorJobId] = useState<number | null>(null);
  const [downloadingJobId, setDownloadingJobId] = useState<number | null>(null);
  const [confirmDiscard, setConfirmDiscard] = useState(false);

  const historyQuery = useBulkImportHistory(orgId, open);
  const createImport = useCreateBulkImport(orgId);
  const errorsQuery = useBulkImportErrors(orgId, open ? expandedErrorJobId : null);

  function resetDraft() {
    setFilename('');
    setCsvText('');
    setIdempotencyKey('');
    setPreview(null);
    setParseError(null);
    setSubmitError(null);
    setDragging(false);
    setExpandedErrorJobId(null);
    setConfirmDiscard(false);
    if (fileInputRef.current) fileInputRef.current.value = '';
  }

  function closeImmediately() {
    resetDraft();
    onOpenChange(false);
  }

  async function handleFileSelected(file: File | null | undefined) {
    if (!file) return;
    setParseError(null);
    setSubmitError(null);
    setPreview(null);
    setCsvText('');

    if (file.size > MAX_IMPORT_CSV_BYTES) {
      setParseError('CSV 文件体积不能超过 2 MiB，请拆分后再试');
      return;
    }

    try {
      const text = await readFileAsText(file);
      if (utf8ByteLength(text) > MAX_IMPORT_CSV_BYTES) {
        setParseError('CSV 内容超过 2 MiB 上限，请拆分后再试');
        return;
      }
      const knownTagNames = knownTags
        ? new Set(knownTags.map((t) => t.name.trim().toLowerCase()))
        : undefined;
      const parsed = parseImportCSVPreview(text, new Date(), knownTagNames);
      setFilename(file.name || 'import.csv');
      setCsvText(text);
      setPreview(parsed);
      setIdempotencyKey(createIdempotencyKey());
    } catch (err) {
      setParseError(err instanceof Error ? err.message : '无法解析 CSV 文件');
    }
  }

  async function handleSubmitImport() {
    if (!preview || preview.validCount === 0 || !csvText || createImport.isPending) return;
    setSubmitError(null);
    const key = idempotencyKey || createIdempotencyKey();
    if (!idempotencyKey) setIdempotencyKey(key);

    try {
      const created = await createImport.mutateAsync({
        filename,
        csvText,
        idempotencyKey: key,
      });
      toast.success(`已提交导入任务「${created.filename}」（共 ${created.total_rows} 条）`);
      setFilename('');
      setCsvText('');
      setPreview(null);
      setIdempotencyKey('');
      if (fileInputRef.current) fileInputRef.current.value = '';
    } catch (err) {
      setSubmitError(formErrorFrom(err));
    }
  }

  async function handleDownloadErrors(jobId: number) {
    if (downloadingJobId !== null) return;
    setDownloadingJobId(jobId);
    try {
      const downloaded = await downloadBulkImportErrorsCSV(orgId, jobId);
      toast.success(`已下载 ${downloaded}`);
    } catch (err) {
      toast.error(getErrorMessage(err));
    } finally {
      setDownloadingJobId(null);
    }
  }

  const jobs = historyQuery.data?.items ?? [];
  const hasNoValidRows = preview !== null && preview.validCount === 0;

  function handleOpenChange(next: boolean) {
    if (!next && createImport.isPending) return;
    if (!next) {
      if (preview !== null) {
        setConfirmDiscard(true);
        return;
      }
      closeImmediately();
      return;
    }
    onOpenChange(true);
  }

  return (
    <>
      <Dialog open={open} onOpenChange={handleOpenChange}>
        <DialogContent
          className="flex max-h-[88vh] max-w-2xl flex-col overflow-hidden"
          onEscapeKeyDown={(e) => {
            if (createImport.isPending) e.preventDefault();
          }}
          onPointerDownOutside={(e) => {
            if (createImport.isPending) e.preventDefault();
          }}
        >
          <DialogHeader>
            <DialogTitle>CSV 批量导入短链</DialogTitle>
            <DialogDescription>
              上传 UTF-8 编码 CSV 文件（单次最多 {MAX_IMPORT_CSV_ROWS} 条、不超过 2 MiB），支持
              url、title、expires_at、tags（分号分隔，须填写组织已创建的标签名）列。
            </DialogDescription>
          </DialogHeader>

          <div className="min-h-0 flex-1 space-y-5 overflow-y-auto pr-1">
            {/* 上传与模板下载区 */}
            <div className="space-y-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <label htmlFor={fileInputId} className="text-xs font-semibold text-ink">
                  1. 选择或拖拽 CSV 文件
                </label>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={() => downloadImportTemplateCSV()}
                >
                  <Download className="size-3.5" />
                  下载示例模板
                </Button>
              </div>

              <div
                onDragOver={(e) => {
                  e.preventDefault();
                  setDragging(true);
                }}
                onDragLeave={() => setDragging(false)}
                onDrop={(e) => {
                  e.preventDefault();
                  setDragging(false);
                  void handleFileSelected(e.dataTransfer.files[0]);
                }}
                className={cn(
                  'flex flex-col items-center justify-center gap-2 rounded-xl border-[1.5px] border-dashed px-4 py-6 text-center transition-colors',
                  dragging
                    ? 'border-ink bg-hl-yellow/25'
                    : 'border-ink/45 bg-paper-warm/45 hover:border-ink',
                )}
              >
                <FileSpreadsheet className="size-7 text-ink-secondary" />
                <div className="space-y-1 text-xs text-ink-secondary">
                  <p>将 .csv 文件拖拽到此处，或点击下方按钮从本地选择</p>
                  <p className="text-muted-foreground">
                    必填列 <span className="font-mono text-ink">url</span> · 可选列{' '}
                    <span className="font-mono text-ink">title, expires_at, tags</span>
                  </p>
                </div>
                <input
                  ref={fileInputRef}
                  id={fileInputId}
                  type="file"
                  accept=".csv,text/csv"
                  aria-label="选择 CSV 文件"
                  onChange={(e) => void handleFileSelected(e.target.files?.[0])}
                  className="sr-only"
                />
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={() => fileInputRef.current?.click()}
                >
                  <Upload className="size-3.5" />
                  选择 CSV 文件
                </Button>
              </div>

              {parseError && <ErrorAlert message={parseError} />}
              {submitError && (
                <ErrorAlert message={submitError.message} error={submitError.error} />
              )}
            </div>

            {/* 预检预览表 */}
            {preview && (
              <div className="space-y-3 rounded-xl border-[1.25px] border-ink bg-card p-3.5">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="space-y-0.5">
                    <p className="text-sm font-semibold text-ink">{filename}</p>
                    <p className="text-xs text-ink-secondary tabular-nums">
                      共解析 {preview.totalRows} 行：预计可通过 {preview.validCount} 条
                      {preview.invalidCount > 0 ? `，预检异常 ${preview.invalidCount} 条` : ''}
                    </p>
                  </div>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    disabled={createImport.isPending}
                    onClick={() => {
                      setPreview(null);
                      setCsvText('');
                      setFilename('');
                      setIdempotencyKey('');
                      setSubmitError(null);
                      if (fileInputRef.current) fileInputRef.current.value = '';
                    }}
                  >
                    重选文件
                  </Button>
                </div>

                {hasNoValidRows && (
                  <ErrorAlert
                    compact
                    message="当前 CSV 中没有可通过预检的有效记录，请修正文件后重新上传。"
                  />
                )}

                <div className="overflow-x-auto rounded-lg border border-border-soft">
                  <table className="w-full text-left text-xs">
                    <thead className="border-b border-border-soft bg-paper-warm/70 text-ink-secondary">
                      <tr>
                        <th className="px-2.5 py-1.5 font-medium">行号</th>
                        <th className="px-2.5 py-1.5 font-medium">目标网址</th>
                        <th className="px-2.5 py-1.5 font-medium">标题</th>
                        <th className="px-2.5 py-1.5 font-medium">标签</th>
                        <th className="px-2.5 py-1.5 font-medium">预检状态</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-border-soft/70">
                      {preview.rows.slice(0, 20).map((row) => (
                        <tr key={row.rowNumber} className={cn(row.error && 'bg-red-50/45')}>
                          <td className="px-2.5 py-1.5 font-mono text-muted-foreground tabular-nums">
                            {row.rowNumber}
                          </td>
                          <td
                            className="max-w-[210px] truncate px-2.5 py-1.5 font-mono text-ink"
                            title={row.url || undefined}
                          >
                            {row.url || '—'}
                          </td>
                          <td
                            className="max-w-[120px] truncate px-2.5 py-1.5 text-ink-secondary"
                            title={row.title || undefined}
                          >
                            {row.title || '—'}
                          </td>
                          <td
                            className="max-w-[100px] truncate px-2.5 py-1.5 text-ink-secondary"
                            title={row.tags || undefined}
                          >
                            {row.tags || '—'}
                          </td>
                          <td className="px-2.5 py-1.5">
                            {row.error ? (
                              <span className="inline-flex items-center gap-1 font-medium text-stamp-red">
                                <AlertTriangle className="size-3 shrink-0" />
                                {row.error}
                              </span>
                            ) : (
                              <span className="inline-flex items-center gap-1 text-emerald-700">
                                <CheckCircle2 className="size-3 shrink-0" />
                                就绪
                              </span>
                            )}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
                {preview.rows.length > 20 && (
                  <p className="text-xs text-muted-foreground">
                    仅展示前 20 行预览，其余 {preview.rows.length - 20} 行将在提交后由后台校验落库。
                  </p>
                )}
              </div>
            )}

            {/* 最近导入记录 */}
            <div className="space-y-2.5">
              <div className="flex items-center justify-between">
                <h3 className="text-xs font-semibold text-ink">2. 最近导入记录</h3>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  disabled={historyQuery.isFetching}
                  onClick={() => void historyQuery.refetch()}
                  className="h-7 px-2 text-xs"
                >
                  <RefreshCw className={cn('size-3', historyQuery.isFetching && 'animate-spin')} />
                  刷新
                </Button>
              </div>

              {historyQuery.isLoading ? (
                <p className="text-xs text-muted-foreground">正在加载导入记录…</p>
              ) : historyQuery.isError ? (
                <ErrorAlert
                  message={getErrorMessage(historyQuery.error)}
                  error={historyQuery.error}
                  onRetry={() => void historyQuery.refetch()}
                />
              ) : jobs.length === 0 ? (
                <div className="rounded-xl border border-border-soft bg-paper-warm/40 px-3.5 py-4 text-center text-xs text-muted-foreground">
                  当前组织暂无批量导入记录
                </div>
              ) : (
                <div className="space-y-2.5">
                  {jobs.map((job) => {
                    const statusMeta = JOB_STATUS_BADGE[job.status];
                    const pct =
                      job.total_rows > 0
                        ? Math.min(100, Math.round((job.processed_rows / job.total_rows) * 100))
                        : 0;
                    const isExpanded = expandedErrorJobId === job.id;

                    return (
                      <div
                        key={job.id}
                        className="space-y-2 rounded-xl border border-ink/35 bg-card p-3"
                      >
                        <div className="flex flex-wrap items-center justify-between gap-2">
                          <div className="flex min-w-0 items-center gap-2">
                            <span
                              className="truncate text-sm font-semibold text-ink"
                              title={job.filename}
                            >
                              {job.filename}
                            </span>
                            <Badge variant={statusMeta.variant}>{statusMeta.label}</Badge>
                          </div>
                          <span className="text-xs text-muted-foreground">
                            {formatRelativeTime(job.created_at)}
                          </span>
                        </div>

                        {(job.status === 'pending' || job.status === 'running') && (
                          <div className="h-1.5 w-full overflow-hidden rounded-full bg-paper-warm">
                            <div
                              className="h-full bg-ink transition-all"
                              style={{ width: `${pct}%` }}
                            />
                          </div>
                        )}

                        <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-ink-secondary">
                          <span className="tabular-nums">
                            已处理 {job.processed_rows}/{job.total_rows} · 成功 {job.succeeded_rows}{' '}
                            · 失败 {job.failed_rows}
                          </span>
                          {job.failed_rows > 0 && (
                            <div className="flex items-center gap-1.5">
                              <Button
                                type="button"
                                variant="outline"
                                size="sm"
                                className="h-7 px-2 text-xs"
                                onClick={() =>
                                  setExpandedErrorJobId((cur) => (cur === job.id ? null : job.id))
                                }
                              >
                                {isExpanded ? '收起失败明细' : '查看失败明细'}
                              </Button>
                              <Button
                                type="button"
                                variant="outline"
                                size="sm"
                                className="h-7 px-2 text-xs"
                                disabled={downloadingJobId === job.id}
                                onClick={() => void handleDownloadErrors(job.id)}
                              >
                                <Download className="size-3" />
                                {downloadingJobId === job.id ? '下载中…' : '下载失败明细 CSV'}
                              </Button>
                            </div>
                          )}
                        </div>

                        {job.status === 'failed' && job.error_message && (
                          <p className="text-xs text-stamp-red">
                            任务异常：{translateAPIError(job.error_message, 500)}
                          </p>
                        )}

                        {isExpanded && (
                          <div className="mt-2 rounded-lg border border-border-soft bg-paper-warm/45 p-2.5 text-xs">
                            {errorsQuery.isLoading ? (
                              <p className="text-muted-foreground">正在加载失败行明细…</p>
                            ) : errorsQuery.isError ? (
                              <p className="text-stamp-red">{getErrorMessage(errorsQuery.error)}</p>
                            ) : (errorsQuery.data?.items.length ?? 0) === 0 ? (
                              <p className="text-muted-foreground">暂无失败明细</p>
                            ) : (
                              <div className="max-h-48 space-y-1.5 overflow-y-auto">
                                {(errorsQuery.data?.items ?? []).map((item) => (
                                  <div
                                    key={item.row_number}
                                    className="flex flex-wrap items-baseline justify-between gap-2 border-b border-border-soft/60 pb-1 last:border-b-0 last:pb-0"
                                  >
                                    <span className="font-mono text-ink">
                                      第 {item.row_number} 行 · {item.raw_url || '(空)'}
                                    </span>
                                    <span className="text-stamp-red">
                                      {translateAPIError(item.error_message, 400, item.error_code)}
                                    </span>
                                  </div>
                                ))}
                              </div>
                            )}
                          </div>
                        )}
                      </div>
                    );
                  })}
                </div>
              )}
            </div>
          </div>

          <DialogFooter className="border-t border-border-soft pt-3">
            {preview ? (
              <>
                <Button
                  type="button"
                  variant="outline"
                  disabled={createImport.isPending}
                  onClick={closeImmediately}
                >
                  取消
                </Button>
                <Button
                  type="button"
                  variant="highlight"
                  disabled={createImport.isPending || hasNoValidRows}
                  onClick={() => void handleSubmitImport()}
                >
                  {createImport.isPending ? (
                    <>
                      <Loader2 className="size-3.5 animate-spin" />
                      提交中…
                    </>
                  ) : (
                    '确认开始导入'
                  )}
                </Button>
              </>
            ) : (
              <Button
                type="button"
                variant="outline"
                disabled={createImport.isPending}
                onClick={closeImmediately}
              >
                完成
              </Button>
            )}
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={confirmDiscard}
        onOpenChange={setConfirmDiscard}
        destructive={false}
        title="放弃待导入的 CSV 文件？"
        description="已解析的文件尚未提交导入，关闭后本次预览内容将会清空。"
        confirmLabel="确认放弃"
        cancelLabel="继续导入"
        onConfirm={closeImmediately}
      />
    </>
  );
}
