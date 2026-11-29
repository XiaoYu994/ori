import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { CountryStampGrid } from './CountryStampGrid';

describe('CountryStampGrid', () => {
  it('renders empty message when all entries are zero', () => {
    render(
      <CountryStampGrid
        items={[{ code: 'CN', label: '中国 (CN)', clicks: 0 }]}
        emptyText="暂无地区数据"
      />,
    );
    expect(screen.getByText('暂无地区数据')).toBeInTheDocument();
  });

  it('folds items beyond maxVisible=6 and expands/collapses on click', async () => {
    const user = userEvent.setup();
    const items = ['CN', 'US', 'SG', 'JP', 'DE', 'GB', 'FR', 'KR'].map((code, idx) => ({
      code,
      label: `地区 ${code}`,
      clicks: 100 - idx * 10,
      previousClicks: 80 - idx * 10,
    }));

    render(<CountryStampGrid items={items} total={440} />);

    expect(screen.getByText('地区 CN')).toBeInTheDocument();
    expect(screen.getByText('地区 GB')).toBeInTheDocument();
    expect(screen.queryByText('地区 FR')).not.toBeInTheDocument();
    expect(screen.queryByText('地区 KR')).not.toBeInTheDocument();

    const expandBtn = screen.getByRole('button', { name: /展开其余 2 个地区/ });
    await user.click(expandBtn);

    expect(screen.getByText('地区 FR')).toBeInTheDocument();
    expect(screen.getByText('地区 KR')).toBeInTheDocument();

    const collapseBtn = screen.getByRole('button', { name: /收起部分地区/ });
    await user.click(collapseBtn);

    expect(screen.queryByText('地区 FR')).not.toBeInTheDocument();
  });
});
