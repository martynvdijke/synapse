import { Page } from '@playwright/test';

export const MOCK_STATUS = { docker_count: 5, npm_count: 8, npm_error: false, monitor_count: 12, running: false, connection_health: { docker: { ok: true }, npm: { ok: true, instances: [{ id: 1, name: 'npm-edge', ok: true }, { id: 2, name: 'npm-internal', ok: true }] }, kuma: { ok: true, instances: [] } } };

export const MOCK_SERVICES = [
  { name: 'web-app', container_name: 'synapse-web-1', type: 'http', url: 'http://web.example.com', in_kuma: true },
  { name: 'api', container_name: 'synapse-api-1', type: 'http', url: 'http://api.example.com', in_kuma: false },
  { name: 'db', container_name: 'synapse-db-1', type: 'other', in_kuma: false },
];

export const MOCK_MONITORS = [
  { id: 1, name: 'Web App Monitor', type: 'http', url: 'http://web.example.com', instance_id: 1, instance_name: 'prod-kuma' },
  { id: 2, name: 'API Health', type: 'http', url: 'http://api.example.com', instance_id: 1, instance_name: 'prod-kuma' },
];

export const MOCK_AUTHELIA_INSTANCES = [
  { id: 1, name: 'main-auth', config_path: '/config/configuration.yml', db_path: '/config/db.sqlite3', default_policy: 'one_factor', overrides: '{"admin.example.com":"bypass"}', auto_sync: true, enabled: true, npm_instance_ids: '[]', created_at: '2024-01-01T00:00:00Z' },
];

export const MOCK_NPM_INSTANCES = [
  { id: 1, name: 'npm-edge', url: 'https://npm1.test', username: 'admin', enabled: true, created_at: '2024-01-01T00:00:00Z' },
  { id: 2, name: 'npm-internal', url: 'https://npm2.test', username: 'admin', enabled: true, created_at: '2024-01-01T00:00:00Z' },
];

export const MOCK_PROXIES = [
  { cname: 'example.com', container: 'web-app', in_kuma: true, source_instance_name: 'npm-edge' },
  { cname: 'api.example.com', container: '', in_kuma: false, source_instance_name: 'npm-edge' },
];

export const MOCK_AUTHELIA_COVERAGE = {
  instances: [
    {
      instance_id: 1,
      instance_name: 'main-auth',
      domains: [
        { domain: 'web.example.com', service: 'web-app', covered: false, policy: 'one_factor' },
      ],
    },
  ],
};

export const MOCK_SERVICE_LINKS = [
  { id: 1, service_name: 'web-app', npm_instance_id: 1, npm_instance_name: 'npm-edge', npm_host_name: 'web.example.com', kuma_instance_id: 1, kuma_instance_name: 'prod-kuma', kuma_monitor_id: 1, kuma_monitor_name: 'Web App Monitor', created_at: '2024-01-01T00:00:00Z' },
];

export const MOCK_SETTINGS = {
  compose_path: '/opt/synapse/docker-compose.yml',
  npm_migrated: true,
  authelia_config_path: '/config/configuration.yml', authelia_db_path: '/config/db.sqlite3',
  authelia_sync_enabled: true, authelia_default_policy: 'one_factor', authelia_sync_overrides: '{"admin.example.com":"bypass"}',
  eink_enabled: false,
  notify_enabled: true, notify_interval_minutes: 30, gotify_url: 'http://gotify:8080', gotify_token: '****', gotify_priority: 5,
  smtp_enabled: true,
  smtp_host: 'smtp.example.com',
  smtp_port: 587,
  smtp_security: 'starttls',
  smtp_username: 'synapse@example.com',
  smtp_password: '****',
  smtp_password_set: true,
  smtp_from_email: 'synapse@example.com',
  smtp_from_name: 'Synapse',
  public_url: 'https://synapse.example.com',
};

export const MOCK_NOTIFY_MISSING = {
  docker: ['synapse-api-1', 'synapse-db-1'],
  npm: ['api.example.com (npm-edge)'],
  fetched_at: new Date().toISOString(),
  degraded: false,
};

export const MOCK_SYNC_HISTORY = [
  { id: 1, source: 'docker', status: 'completed', started_at: new Date().toISOString(), added: 3, skipped: 1, failed: 0, error_message: '' },
  { id: 2, source: 'npm', status: 'completed_with_errors', started_at: new Date(Date.now() - 86400000).toISOString(), added: 1, skipped: 0, failed: 2, error_message: 'Connection timeout' },
];

export const MOCK_LOGS = {
  entries: [
    { timestamp: '2025-01-15T10:00:00Z', level: 'info', source: 'app', message: 'Synapse started', duration: 0, error: '', error_kind: '', metadata: {} },
    { timestamp: '2025-01-15T10:00:01Z', level: 'info', source: 'kuma', message: 'Kuma sync completed', duration: 1200, error: '', error_kind: '', metadata: { instance: 'kuma-1' } },
    { timestamp: '2025-01-15T10:00:02Z', level: 'warn', source: 'npm', message: 'NPM connection timeout', duration: 0, error: 'timeout', error_kind: 'network', metadata: { instance: 'npm-edge' } },
    { timestamp: '2025-01-15T10:00:03Z', level: 'error', source: 'sync', message: 'Sync failed', duration: 0, error: 'connection refused', error_kind: 'network', metadata: {} },
  ],
  total: 4,
  has_more: true,
};

export async function setupBaseMocks(page: Page) {
  await page.route('**/api/status', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(MOCK_STATUS) });
  });
  await page.route('**/api/services', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(MOCK_SERVICES) });
  });
  await page.route(/\/api\/monitors/, async (route) => {
    const url = route.request().url();
    if (url.includes('/stats?')) {
      // Monitor stats endpoint
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ id: 1, status: 1, uptime_24h: 99.9, uptime_7d: 99.5, uptime_1y: 99.0, avg_ping: 45.2, last_msg: 'OK', cert_info: '' }) });
    } else {
      // Monitor list endpoint
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(MOCK_MONITORS) });
    }
  });
  await page.route('**/api/npm-instances', async (route) => {
    if (route.request().method() === 'POST') {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ id: 3 }) });
    } else {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(MOCK_NPM_INSTANCES) });
    }
  });
  await page.route('**/api/proxies', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(MOCK_PROXIES) });
  });
  await page.route('**/api/sync/history', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(MOCK_SYNC_HISTORY) });
  });
  await page.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'saved' }) });
    } else {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(MOCK_SETTINGS) });
    }
  });
  await page.route('**/api/tokens', async (route) => {
    if (route.request().method() === 'POST') {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ id: 1, name: 'browser', token: 'test-bearer-token', created_at: '2026-01-01T00:00:00Z', expires_at: null }) });
    } else {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([]) });
    }
  });
  await page.route('**/api/tokens/*/revoke', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'revoked', id: 1 }) });
  });
  await page.route('**/api/tokens/*/rotate', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ id: 1, token: 'rotated-test-token' }) });
  });
  await page.route('**/api/sync/progress', async (route) => {
    await route.fulfill({ status: 200, headers: { 'content-type': 'text/event-stream' }, body: 'data: {}\n\n' });
  });
  await page.route('**/api/auth/me', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ id: 1, username: 'admin', email: 'admin@example.com', email_verified: true, is_admin: true, oidc: false }) });
  });
  await page.route('**/api/auth/invites/*', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ valid: true, expires_at: null }) });
  });
  await page.route('**/api/auth/register', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'ok', user_id: 9, email_verified: false, email_verification_sent: true }) });
  });
  await page.route('**/api/auth/verify-email', async (route) => {
    await route.fulfill({ status: 400, contentType: 'application/json', body: JSON.stringify({ error: 'Invalid or expired verification token' }) });
  });
  await page.route('**/api/users', async (route) => {
    if (route.request().method() === 'POST') {
      const body = JSON.parse(route.request().postData() || '{}');
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ user: { id: 9, username: body.username || 'user', email: body.email || '', email_verified: true, is_admin: !!body.is_admin }, authelia_provisioned: false }) });
    } else {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([
        { id: 1, username: 'admin', email: 'admin@example.com', email_verified: true, is_admin: true },
        { id: 2, username: 'invitee', email: 'invitee@example.com', email_verified: false, is_admin: false },
      ]) });
    }
  });
  await page.route('**/api/users/*', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'deleted' }) });
  });
  await page.route('**/api/invites', async (route) => {
    if (route.request().method() === 'POST') {
      const body = JSON.parse(route.request().postData() || '{}');
      const now = new Date().toISOString();
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({
        id: 1, code: 'testinvitecode', note: body.note || '', created_at: now, status: 'active',
        recipient_email: body.email || undefined,
        email_sent: !!body.email,
        email_sent_at: body.email ? now : undefined,
      }) });
    } else {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([
        { id: 1, code: 'testinvitecode', note: 'Test invite', created_at: new Date().toISOString(), status: 'active', recipient_email: 'invitee@example.com', email_sent_at: null },
      ]) });
    }
  });
  await page.route('**/api/invites/*/revoke', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'revoked' }) });
  });
  await page.route('**/api/invites/*/send-email', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({
      id: 1, code: 'testinvitecode', recipient_email: 'invitee@example.com', email_sent: true, email_sent_at: new Date().toISOString(), status: 'active',
    }) });
  });
  await page.route('**/api/email/test', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'sent', to: 'admin@example.com' }) });
  });
  await page.route('**/api/authelia/whitelist', async (route) => {
    if (route.request().method() === 'POST') {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'added', added: true, ip: '192.168.1.50', instance_id: 1 }) });
    } else {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ instance_id: 1, entries: ['127.0.0.1/32'] }) });
    }
  });
  await page.route('**/api/authelia/whitelist/remove', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'removed', removed: true }) });
  });
  await page.route('**/api/logout', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({}) });
  });
  await page.route('**/api/login', async (route) => {
    if (route.request().method() === 'POST') {
      const body = JSON.parse(route.request().postData() || '{}');
      if (body.username === 'admin' && body.password === 'correct') {
        await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ ok: true }) });
      } else {
        await route.fulfill({ status: 401, contentType: 'application/json', body: JSON.stringify({ error: 'Invalid credentials' }) });
      }
    }
  });
  await page.route('**/api/kuma-instances', async (route) => {
    const instances = [{ id: 1, name: 'prod-kuma', url: 'http://kuma:3001', username: 'admin', enabled: true, created_at: '2024-01-01T00:00:00Z' }];
    if (route.request().method() === 'POST') {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ id: 2 }) });
    } else {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(instances) });
    }
  });
  await page.route('**/api/kuma-instances/*/test', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ ok: true, message: 'Connection OK' }) });
  });
  await page.route('**/api/kuma-instances/*', async (route) => {
    if (route.request().method() === 'DELETE') {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'deleted' }) });
    } else {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ ok: true }) });
    }
  });
  await page.route(/\/api\/logs(?:\?|$)/, async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(MOCK_LOGS.entries) });
  });
  await page.route(/\/api\/logs\/stream/, async (route) => {
    // Simulate an SSE connection that stays open. Send one keepalive then hold.
    await route.fulfill({ status: 200, headers: { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' }, body: ': keepalive\n\n' });
  });
  await page.route('**/api/authelia/status', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ configured: false, message: 'Not configured' }) });
  });
  await page.route('**/api/authelia/coverage', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(MOCK_AUTHELIA_COVERAGE) });
  });
  await page.route('**/api/authelia-instances', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(MOCK_AUTHELIA_INSTANCES) });
  });
  await page.route('**/api/npm/proxy-hosts', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([]) });
  });
  await page.route('**/api/service-links', async (route) => {
    const method = route.request().method();
    if (method === 'POST') {
      const body = JSON.parse(route.request().postData() || '{}');
      const link = {
        id: 1,
        service_name: body.service_name,
        npm_instance_id: 1,
        npm_instance_name: 'npm-edge',
        npm_host_name: 'web.example.com',
        kuma_instance_id: 1,
        kuma_instance_name: 'prod-kuma',
        kuma_monitor_id: 1,
        kuma_monitor_name: 'Web App Monitor',
        created_at: new Date().toISOString(),
      };
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          link,
          authelia_actions: [
            { action: 'add', cname: 'web.example.com', policy: 'one_factor', message: 'Added rule for web.example.com with policy one_factor' },
          ],
        }),
      });
    } else {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(MOCK_SERVICE_LINKS) });
    }
  });
  await page.route('**/api/service-links/*', async (route) => {
    const method = route.request().method();
    if (method === 'DELETE') {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'deleted' }) });
    } else {
      const body = JSON.parse(route.request().postData() || '{}');
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          link: { id: 1, service_name: body.service_name, npm_instance_id: 1, npm_host_name: 'web.example.com', created_at: new Date().toISOString() },
          authelia_actions: [],
        }),
      });
    }
  });
  await page.route('**/api/authelia/alerts', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([]) });
  });
  await page.route('**/api/authelia/temp-access', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([]) });
  });
  await page.route('**/api/authelia/sync', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ dry_run: true, added: 0, skipped: 0, actions: [] }) });
  });
  await page.route('**/api/monitors/*/stats', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ id: 1, status: 1, uptime_24h: 99.9, uptime_7d: 99.5, uptime_1y: 99.0, avg_ping: 45.2, last_msg: 'OK', cert_info: '' }) });
  });
  await page.route('**/api/notify/missing', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(MOCK_NOTIFY_MISSING) });
  });
  await page.route('**/api/notify/test', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ ok: true, message: 'Test notification sent' }) });
  });
}

export async function setupSyncMocks(page: Page) {
  await page.route('**/api/sync/docker', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'started' }) });
  });
  await page.route('**/api/sync/npm', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'started' }) });
  });
}

export async function setupTestConnectionMocks(page: Page) {
  await page.route('**/api/test/kuma', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ ok: true, message: 'Connection OK' }) });
  });
  await page.route('**/api/test/npm', async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ ok: false, message: 'Connection failed' }) });
  });
}
