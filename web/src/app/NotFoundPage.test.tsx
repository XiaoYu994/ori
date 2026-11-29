import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { NotFoundPage } from './NotFoundPage';
import { ROUTE_PATTERNS } from './routes';

describe('NotFoundPage', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('renders standalone 404 postcard with requested path and navigates back to workspace', async () => {
    const user = userEvent.setup();
    render(
      <MemoryRouter initialEntries={['/unknown/page?ref=test']}>
        <Routes>
          <Route path={ROUTE_PATTERNS.root} element={<div>root destination</div>} />
          <Route path="*" element={<NotFoundPage />} />
        </Routes>
      </MemoryRouter>,
    );

    expect(screen.getByRole('heading', { name: '找不到这个页面' })).toBeInTheDocument();
    expect(screen.getByText('该地址不存在或已失效。')).toBeInTheDocument();
    expect(screen.getByText('/unknown/page?ref=test')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '返回工作台' }));
    expect(await screen.findByText('root destination')).toBeInTheDocument();
  });

  it('navigates back to previous route when history has a prior entry', async () => {
    const user = userEvent.setup();
    render(
      <MemoryRouter initialEntries={['/login', '/missing-route']} initialIndex={1}>
        <Routes>
          <Route path={ROUTE_PATTERNS.login} element={<div>previous login page</div>} />
          <Route path="*" element={<NotFoundPage />} />
        </Routes>
      </MemoryRouter>,
    );

    await user.click(screen.getByRole('button', { name: '返回上一页' }));
    expect(await screen.findByText('previous login page')).toBeInTheDocument();
  });

  it('renders embedded 404 inside org routes and links back to current org links page', async () => {
    const user = userEvent.setup();
    render(
      <MemoryRouter initialEntries={['/orgs/7/nonexistent']}>
        <Routes>
          <Route path={ROUTE_PATTERNS.orgLinks} element={<div>org 7 links</div>} />
          <Route path="/orgs/:orgId/*" element={<NotFoundPage embedded />} />
        </Routes>
      </MemoryRouter>,
    );

    expect(screen.getByRole('heading', { name: '找不到这个页面' })).toBeInTheDocument();
    expect(screen.getByText('/orgs/7/nonexistent')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '返回短链管理' }));
    expect(await screen.findByText('org 7 links')).toBeInTheDocument();
  });
});
