import { describe, expect, it } from 'vitest';
import { MAX_IMPORT_CSV_ROWS, parseImportCSVPreview } from './csv-utils';

describe('parseImportCSVPreview', () => {
  it('parses UTF-8 BOM, quoted commas/newlines, escaped quotes, and tolerates errors.csv headers', () => {
    const now = new Date('2026-11-29T10:00:00Z');
    const raw =
      '\uFEFFrow_number,URL,title,expires_at,tags,error_code,error_message\n' +
      '3,"https://example.com/a?q=1,2","夏季 ""限量"",促销",2099-01-01T00:00:00Z,"vip;Promo;VIP",INVALID_URL,old err\n' +
      '4,ftp://bad.example.com,无效协议,,tag1\n' +
      '5,https://example.com/nl,"跨行\n标题",,\n';

    const preview = parseImportCSVPreview(raw, now);
    expect(preview.totalRows).toBe(3);
    expect(preview.validCount).toBe(1);
    expect(preview.invalidCount).toBe(2);
    expect(preview.rows[0]).toMatchObject({
      rowNumber: 1,
      url: 'https://example.com/a?q=1,2',
      title: '夏季 "限量",促销',
      tags: 'vip;Promo;VIP',
    });
    expect(preview.rows[0]?.error).toBeUndefined();
    expect(preview.rows[1]?.error).toContain('http/https');
    expect(preview.rows[2]?.error).toContain('控制字符');
  });

  it('rejects empty CSV, missing url column, unclosed quote, and >5000 rows', () => {
    expect(() => parseImportCSVPreview('   \n')).toThrow('CSV 文件为空');
    expect(() => parseImportCSVPreview('title,tags\nhi,vip\n')).toThrow('必填列 url');
    expect(() => parseImportCSVPreview('url\n"https://a.com\n')).toThrow('引号未闭合');

    const tooMany = [
      'url',
      ...Array.from({ length: MAX_IMPORT_CSV_ROWS + 1 }, () => 'https://a.com'),
    ].join('\n');
    expect(() => parseImportCSVPreview(tooMany)).toThrow(`${MAX_IMPORT_CSV_ROWS}`);
  });

  it('flags unknown tags case-insensitively when knownTagNames is provided', () => {
    const now = new Date('2026-11-29T10:00:00Z');
    const known = new Set(['prod', 'golang']);
    const raw =
      'url,title,tags\n' +
      'https://go.dev/doc,Valid,PROD;Golang\n' +
      'https://example.com/miss,Missing,prod;unknown_tag\n';

    const preview = parseImportCSVPreview(raw, now, known);
    expect(preview.validCount).toBe(1);
    expect(preview.invalidCount).toBe(1);
    expect(preview.rows[0]?.error).toBeUndefined();
    expect(preview.rows[1]?.error).toContain('标签「unknown_tag」尚未创建');
  });
});
