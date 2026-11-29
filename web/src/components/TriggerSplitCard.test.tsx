import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { TriggerSplitCard } from './TriggerSplitCard';

describe('TriggerSplitCard', () => {
  it('renders empty state when there are no non-zero triggers', () => {
    render(
      <TriggerSplitCard
        items={[{ key: 'click', label: '直接访问', clicks: 0 }]}
        emptyText="暂无访问方式数据"
      />,
    );
    expect(screen.getByText('暂无访问方式数据')).toBeInTheDocument();
  });

  it('renders dual-segment ratio bar, percentages, counts, and deltas', () => {
    render(
      <TriggerSplitCard
        total={100}
        items={[
          { key: 'click', label: '直接访问', clicks: 70, previousClicks: 50 },
          { key: 'qr', label: '二维码扫码', clicks: 30, previousClicks: 35 },
        ]}
      />,
    );

    expect(screen.getByRole('img', { name: /直接访问 70%.*二维码扫码 30%/ })).toBeInTheDocument();
    expect(screen.getByText('直接访问')).toBeInTheDocument();
    expect(screen.getByText('二维码扫码')).toBeInTheDocument();
    expect(screen.getByText('70')).toBeInTheDocument();
    expect(screen.getByText('30')).toBeInTheDocument();
    expect(screen.getByText('+20')).toBeInTheDocument();
    expect(screen.getByText('-5')).toBeInTheDocument();
  });
});
