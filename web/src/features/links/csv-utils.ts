import { utf8ByteLength } from '@/lib/form-helpers';

export const MAX_IMPORT_CSV_BYTES = 2 * 1024 * 1024;
export const MAX_IMPORT_CSV_ROWS = 5000;
export const MAX_TAGS_PER_LINK = 10;

export const IMPORT_TEMPLATE_CSV =
  'url,title,expires_at,tags\nhttps://example.com/campaign,春季大促落地页,2099-12-31T23:59:59Z,promo;vip\n';

const ALLOWED_HEADERS = new Set([
  'url',
  'title',
  'expires_at',
  'tags',
  'row_number',
  'error_code',
  'error_message',
]);

export interface ParsedCSVRow {
  rowNumber: number;
  url: string;
  title: string;
  expires_at: string;
  tags: string;
  error?: string;
}

export interface ParsedCSVPreview {
  totalRows: number;
  validCount: number;
  invalidCount: number;
  rows: ParsedCSVRow[];
}

export function downloadImportTemplateCSV(): void {
  if (typeof URL.createObjectURL !== 'function') return;
  const blob = new Blob([IMPORT_TEMPLATE_CSV], { type: 'text/csv;charset=utf-8' });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = 'shortlinks-import-template.csv';
  a.rel = 'noopener';
  document.body.append(a);
  a.click();
  a.remove();
  globalThis.setTimeout(() => URL.revokeObjectURL(url), 1000);
}

/**
 * 解析 RFC 4180 CSV 文本：支持 UTF-8 BOM 剥离、双引号转义与单元格内换行/逗号，
 * 校验表头、行数上限并做轻量本地预检以便上传前即时提示坏行；
 * 传入 knownTagNames（小写集合）时同步预检标签是否已在当前组织创建，避免提交后整批因 TAG_NOT_FOUND 失败。
 */
export function parseImportCSVPreview(
  rawText: string,
  now: Date = new Date(),
  knownTagNames?: ReadonlySet<string>,
): ParsedCSVPreview {
  const cleanText = rawText.startsWith('\uFEFF') ? rawText.slice(1) : rawText;
  if (!cleanText.trim()) {
    throw new Error('CSV 文件为空，请下载示例模板填写后再上传');
  }

  const records = parseRFC4180Records(cleanText);
  if (records.length === 0) {
    throw new Error('CSV 文件缺少表头行');
  }

  const headerRow = records[0] ?? [];
  const colIndex = parseHeaderColumns(headerRow);
  const dataRecords = records.slice(1);
  if (dataRecords.length === 0) {
    throw new Error('CSV 至少需要包含 1 行数据（不能只有表头）');
  }
  if (dataRecords.length > MAX_IMPORT_CSV_ROWS) {
    throw new Error(`单次最多导入 ${MAX_IMPORT_CSV_ROWS} 条，当前共 ${dataRecords.length} 条`);
  }

  const rows: ParsedCSVRow[] = new Array(dataRecords.length);
  let validCount = 0;
  let invalidCount = 0;

  for (let i = 0; i < dataRecords.length; i += 1) {
    const rec = dataRecords[i] ?? [];
    if (rec.length > headerRow.length) {
      throw new Error(`第 ${i + 2} 行列数多于表头（若内容含英文逗号请用双引号包裹）`);
    }
    const row: ParsedCSVRow = {
      rowNumber: i + 1,
      url: colIndex.url >= 0 ? (rec[colIndex.url] ?? '') : '',
      title: colIndex.title >= 0 ? (rec[colIndex.title] ?? '') : '',
      expires_at: colIndex.expires_at >= 0 ? (rec[colIndex.expires_at] ?? '') : '',
      tags: colIndex.tags >= 0 ? (rec[colIndex.tags] ?? '') : '',
    };
    const issue = validatePreviewRow(row, now, knownTagNames);
    if (issue) {
      row.error = issue;
      invalidCount += 1;
    } else {
      validCount += 1;
    }
    rows[i] = row;
  }

  return {
    totalRows: rows.length,
    validCount,
    invalidCount,
    rows,
  };
}

function parseHeaderColumns(header: string[]): {
  url: number;
  title: number;
  expires_at: number;
  tags: number;
} {
  let url = -1;
  let title = -1;
  let expires_at = -1;
  let tags = -1;
  const seen = new Set<string>();

  for (let i = 0; i < header.length; i += 1) {
    const name = (header[i] ?? '').trim().toLowerCase();
    if (!name) {
      throw new Error('CSV 表头存在空列名');
    }
    if (seen.has(name)) {
      throw new Error(`CSV 表头存在重复列：${name}`);
    }
    if (!ALLOWED_HEADERS.has(name)) {
      throw new Error(`CSV 包含不支持的列名：${name}（支持 url,title,expires_at,tags）`);
    }
    seen.add(name);
    if (name === 'url') url = i;
    else if (name === 'title') title = i;
    else if (name === 'expires_at') expires_at = i;
    else if (name === 'tags') tags = i;
  }

  if (url < 0) {
    throw new Error('CSV 表头必须包含必填列 url');
  }
  return { url, title, expires_at, tags };
}

function parseRFC4180Records(input: string): string[][] {
  const rows: string[][] = [];
  let row: string[] = [];
  let field = '';
  let inQuotes = false;
  let fieldStarted = false;

  for (let i = 0; i < input.length; i += 1) {
    const ch = input[i]!;
    if (inQuotes) {
      if (ch === '"') {
        if (input[i + 1] === '"') {
          field += '"';
          i += 1;
        } else {
          inQuotes = false;
        }
      } else {
        field += ch;
      }
      continue;
    }

    if (ch === '"' && !fieldStarted) {
      inQuotes = true;
      fieldStarted = true;
      continue;
    }
    if (ch === ',') {
      row.push(field);
      field = '';
      fieldStarted = false;
      continue;
    }
    if (ch === '\r' || ch === '\n') {
      if (ch === '\r' && input[i + 1] === '\n') {
        i += 1;
      }
      // 跳过行末完全空白的回车换行，与 Go encoding/csv 行为一致。
      if (row.length === 0 && field === '' && !fieldStarted) {
        continue;
      }
      row.push(field);
      rows.push(row);
      row = [];
      field = '';
      fieldStarted = false;
      continue;
    }
    field += ch;
    fieldStarted = true;
  }

  if (inQuotes) {
    throw new Error('CSV 引号未闭合，请检查格式后重试');
  }
  if (fieldStarted || row.length > 0) {
    row.push(field);
    rows.push(row);
  }
  return rows;
}

function hasControlChar(s: string): boolean {
  for (let i = 0; i < s.length; i += 1) {
    const code = s.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return true;
  }
  return false;
}

function validatePreviewRow(
  row: ParsedCSVRow,
  now: Date,
  knownTagNames?: ReadonlySet<string>,
): string | undefined {
  const url = row.url.trim();
  if (!url) return '目标网址不能为空';
  if (utf8ByteLength(url) > 2048) return '目标网址超过 2048 字节上限';
  if (/\s/.test(url)) return '目标网址不能包含空白字符';
  try {
    const parsed = new URL(url);
    if ((parsed.protocol !== 'http:' && parsed.protocol !== 'https:') || !parsed.hostname) {
      return '仅支持有效的 http/https 链接';
    }
  } catch {
    return '目标网址格式无效';
  }

  const title = row.title.trim();
  if (title) {
    if (utf8ByteLength(title) > 200) return '标题不能超过 200 字节';
    if (hasControlChar(title)) return '标题不能包含控制字符';
  }

  const exp = row.expires_at.trim();
  if (exp) {
    const ts = Date.parse(exp);
    if (Number.isNaN(ts)) return '过期时间须为有效 RFC3339 格式';
    if (ts <= now.getTime()) return '过期时间必须晚于当前时刻';
  }

  const rawTags = row.tags.trim();
  if (rawTags) {
    const seen = new Set<string>();
    for (const part of rawTags.split(';')) {
      const t = part.trim();
      if (!t) continue;
      if (utf8ByteLength(t) > 50 || hasControlChar(t)) {
        return '单个标签名须为 1~50 字节且不含控制字符';
      }
      const lower = t.toLowerCase();
      if (knownTagNames && !knownTagNames.has(lower)) {
        return `标签「${t}」尚未创建，请先在标签管理中新建`;
      }
      seen.add(lower);
      if (seen.size > MAX_TAGS_PER_LINK) {
        return `单条短链最多绑定 ${MAX_TAGS_PER_LINK} 个标签`;
      }
    }
  }

  return undefined;
}
