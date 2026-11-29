import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Monitor, Smartphone } from 'lucide-react';
import { describe, expect, it } from 'vitest';
import { PaperDonutChart } from './PaperDonutChart';

describe('PaperDonutChart', () => {
  it('renders empty state when all values are zero', () => {
    render(
      <PaperDonutChart
        items={[{ key: 'desktop', label: '桌面端', value: 0 }]}
        emptyText="暂无分布数据"
      />,
    );
    expect(screen.getByText('暂无分布数据')).toBeInTheDocument();
  });

  it('renders a single 100% slice without degenerating and omits bogus long-tail text', () => {
    render(
      <PaperDonutChart
        centerLabel="点击"
        total={25}
        items={[{ key: 'desktop', label: '桌面端', value: 25, icon: Monitor }]}
      />,
    );
    expect(screen.getByRole('img', { name: /25/ })).toBeInTheDocument();
    expect(screen.getByText('桌面端')).toBeInTheDocument();
    expect(screen.getByText('100%')).toBeInTheDocument();
    expect(screen.queryByText(/长尾归类/)).not.toBeInTheDocument();
  });

  it('updates center readout on legend hover and shows long-tail notice when total exceeds shown sum', async () => {
    const user = userEvent.setup();
    render(
      <PaperDonutChart
        centerLabel="点击"
        total={120}
        items={[
          { key: 'desktop', label: '桌面端', value: 60, previousValue: 50, icon: Monitor },
          { key: 'mobile', label: '移动端', value: 40, previousValue: 45, icon: Smartphone },
        ]}
      />,
    );

    expect(screen.getByText('120')).toBeInTheDocument();
    expect(screen.getByText(/另有 20 次点击来自长尾归类/)).toBeInTheDocument();
    expect(screen.getByText('+10')).toBeInTheDocument();
    expect(screen.getByText('-5')).toBeInTheDocument();

    await user.hover(screen.getByText('移动端'));
    expect(screen.getAllByText('33%').length).toBeGreaterThanOrEqual(1);
    expect(screen.getAllByText('40')).toHaveLength(2);
  });

  it('folds slices beyond 6 into a single 其他（N 项） bucket without emitting long-tail text', () => {
    const items = Array.from({ length: 8 }, (_, idx) => ({
      key: `b${idx + 1}`,
      label: `浏览器 ${idx + 1}`,
      value: 10,
      previousValue: 8,
    }));

    render(<PaperDonutChart centerLabel="分布合计" total={80} items={items} />);

    expect(screen.getByText('浏览器 1')).toBeInTheDocument();
    expect(screen.getByText('浏览器 5')).toBeInTheDocument();
    expect(screen.queryByText('浏览器 6')).not.toBeInTheDocument();
    expect(screen.getByText('其他（3 项）')).toBeInTheDocument();
    expect(screen.getByText('30')).toBeInTheDocument();
    expect(screen.queryByText(/长尾归类/)).not.toBeInTheDocument();
  });
});
