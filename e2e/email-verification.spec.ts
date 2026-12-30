import { test, expect, Page } from '@playwright/test';
import { setupBaseMocks } from './helpers';

async function waitForDashboard(page: Page) {
  await page.waitForFunction(() => {
    const el = document.getElementById('stat-docker');
    return el && el.textContent !== '' && !el.querySelector('.skeleton');
  }, { timeout: 10000 });
}

async function openSettings(page: Page) {
  await page.click('#tab-btn-settings');
  await page.waitForFunction(() => {
    const el = document.getElementById('s-smtp-host') as HTMLInputElement | null;
    return el && el.value !== '';
  }, { timeout: 10000 });
}

test.describe('Settings — Email / SMTP', () => {
  test.beforeEach(async ({ page }) => {
    await setupBaseMocks(page);
    await page.goto('/');
    await waitForDashboard(page);
  });

  test('loads SMTP settings, quick-nav chip and password hint', async ({ page }) => {
    await openSettings(page);
    await expect(page.locator('[data-scroll-to="settings-email"]')).toBeVisible();
    await page.click('[data-scroll-to="settings-email"]');
    await expect(page.locator('#settings-email')).toBeVisible();

    await expect(page.locator('#s-smtp-enabled')).toBeChecked();
    await expect(page.locator('#s-smtp-host')).toHaveValue('smtp.example.com');
    await expect(page.locator('#s-smtp-port')).toHaveValue('587');
    await expect(page.locator('#s-smtp-security')).toHaveValue('starttls');
    await expect(page.locator('#s-smtp-username')).toHaveValue('synapse@example.com');
    await expect(page.locator('#s-smtp-from-email')).toHaveValue('synapse@example.com');
    await expect(page.locator('#s-smtp-from-name')).toHaveValue('Synapse');
    await expect(page.locator('#s-smtp-public-url')).toHaveValue('https://synapse.example.com');
    await expect(page.locator('#s-smtp-password')).toHaveValue('');
    await expect(page.locator('#s-smtp-password')).toHaveAttribute('placeholder', /configured/);
    await expect(page.locator('#s-smtp-password-hint')).toContainText('already stored');
    await expect(page.locator('#btn-smtp-test')).toBeVisible();
  });

  test('saves SMTP fields and omits an unchanged password', async ({ page }) => {
    await openSettings(page);
    await page.fill('#s-smtp-host', 'smtp.new.example');
    await page.fill('#s-smtp-port', '465');
    await page.selectOption('#s-smtp-security', 'tls');
    await page.fill('#s-smtp-from-name', 'Synapse Alerts');
    await page.fill('#s-smtp-public-url', 'https://alerts.example.com');

    const savePromise = page.waitForResponse(
      (resp) => resp.url().includes('/api/settings') && resp.request().method() === 'POST'
    );
    await page.click('#settings-form button[type="submit"]');
    const response = await savePromise;
    const body = JSON.parse(response.request().postData() || '{}');
    expect(body.smtp_enabled).toBe(true);
    expect(body.smtp_host).toBe('smtp.new.example');
    expect(body.smtp_port).toBe(465);
    expect(body.smtp_security).toBe('tls');
    expect(body.smtp_username).toBe('synapse@example.com');
    expect(body.smtp_from_name).toBe('Synapse Alerts');
    expect(body.public_url).toBe('https://alerts.example.com');
    expect('smtp_password' in body).toBe(false);

    await page.fill('#s-smtp-password', 'app-password-123');
    const savePromise2 = page.waitForResponse(
      (resp) => resp.url().includes('/api/settings') && resp.request().method() === 'POST'
    );
    await page.click('#settings-form button[type="submit"]');
    const response2 = await savePromise2;
    const body2 = JSON.parse(response2.request().postData() || '{}');
    expect(body2.smtp_password).toBe('app-password-123');
  });

  test('send test email button disables while sending and reports success', async ({ page }) => {
    let release: () => void = () => {};
    const gate = new Promise<void>((resolve) => { release = resolve; });
    let sawRequest = false;
    await page.route('**/api/email/test', async (route) => {
      sawRequest = route.request().method() === 'POST';
      await gate;
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'sent', to: 'admin@example.com' }) });
    });

    await openSettings(page);
    await page.click('#btn-smtp-test');
    await expect(page.locator('#btn-smtp-test')).toBeDisabled();
    await expect.poll(() => sawRequest).toBe(true);
    release();
    await expect(page.locator('.toast-msg.toast-success')).toContainText('Test email sent to admin@example.com');
    await expect(page.locator('#btn-smtp-test')).toBeEnabled();
  });

  test('send test email shows server error', async ({ page }) => {
    await page.route('**/api/email/test', async (route) => {
      await route.fulfill({ status: 400, contentType: 'application/json', body: JSON.stringify({ error: 'SMTP is disabled' }) });
    });
    await openSettings(page);
    await page.click('#btn-smtp-test');
    await expect(page.locator('.toast-msg.toast-error')).toContainText('SMTP is disabled');
    await expect(page.locator('#btn-smtp-test')).toBeEnabled();
  });
});

test.describe('Settings — Invite email and local users', () => {
  test.beforeEach(async ({ page }) => {
    await setupBaseMocks(page);
    await page.goto('/');
    await waitForDashboard(page);
  });

  test('local users show verified and unverified email indicators', async ({ page }) => {
    await openSettings(page);
    const users = page.locator('#admin-users-list');
    await expect(users).toContainText('admin@example.com');
    await expect(users).toContainText('invitee@example.com');
    await expect(users.locator('.badge.bg-success')).toContainText('Verified');
    await expect(users.locator('.badge.bg-warning')).toContainText('Unverified');
  });

  test('invite list shows recipient email, sent state and Send email action', async ({ page }) => {
    let sendRequested = false;
    await page.route('**/api/invites/1/send-email', async (route) => {
      sendRequested = route.request().method() === 'POST';
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          id: 1, code: 'testinvitecode', recipient_email: 'invitee@example.com',
          email_sent: true, email_sent_at: new Date().toISOString(), status: 'active',
        }),
      });
    });
    await openSettings(page);
    const invites = page.locator('#admin-invites-list');
    await expect(invites).toContainText('invitee@example.com');
    await expect(invites).toContainText('Not sent');
    const sendBtn = invites.locator('button', { hasText: 'Send email' });
    await expect(sendBtn).toBeVisible();
    await sendBtn.click();
    await expect.poll(() => sendRequested).toBe(true);
    await expect(page.locator('.toast-msg.toast-success')).toContainText('Invite email sent to invitee@example.com');
  });

  test('already-sent invite offers Resend email', async ({ page }) => {
    await page.route('**/api/invites', async (route) => {
      if (route.request().method() === 'GET') {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify([
            { id: 1, code: 'testinvitecode', note: 'Sent invite', created_at: new Date().toISOString(), status: 'active', recipient_email: 'invitee@example.com', email_sent_at: new Date().toISOString() },
          ]),
        });
      } else {
        await route.fallback();
      }
    });
    await openSettings(page);
    const invites = page.locator('#admin-invites-list');
    await expect(invites).toContainText('Sent');
    await expect(invites.locator('button', { hasText: 'Resend email' })).toBeVisible();
  });

  test('creating an invite with a recipient email sends email and clears the field', async ({ page }) => {
    await openSettings(page);
    await page.fill('#invite-email', 'newperson@example.com');
    const requestPromise = page.waitForRequest((req) =>
      req.url().endsWith('/api/invites') && req.method() === 'POST'
    );
    const responsePromise = page.waitForResponse((resp) =>
      resp.url().endsWith('/api/invites') && resp.request().method() === 'POST'
    );
    await page.click('#btn-admin-invite-create');
    const request = await requestPromise;
    await responsePromise;
    const body = JSON.parse(request.postData() || '{}');
    expect(body.email).toBe('newperson@example.com');
    await expect(page.locator('#invite-created')).toBeVisible();
    await expect(page.locator('#invite-created')).toContainText('Invite email sent to newperson@example.com');
    await expect(page.locator('#invite-created')).toHaveClass(/alert-success/);
    await expect(page.locator('#invite-created')).toContainText('testinvitecode');
    await expect(page.locator('#invite-email')).toHaveValue('');
  });

  test('failed invite email shows a warning but keeps the invite link', async ({ page }) => {
    await page.route('**/api/invites', async (route) => {
      if (route.request().method() === 'POST') {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            id: 1, code: 'testinvitecode', note: '', created_at: new Date().toISOString(), status: 'active',
            recipient_email: 'fail@example.com', email_sent: false, email_error: 'SMTP connection refused',
          }),
        });
      } else {
        await route.fallback();
      }
    });
    await openSettings(page);
    await page.fill('#invite-email', 'fail@example.com');
    await page.click('#btn-admin-invite-create');
    const created = page.locator('#invite-created');
    await expect(created).toBeVisible();
    await expect(created).toHaveClass(/alert-warning/);
    await expect(created).toContainText('could not be sent');
    await expect(created).toContainText('SMTP connection refused');
    await expect(created).toContainText('testinvitecode');
    await expect(created.locator('input[aria-label="Invite registration link"]')).toHaveValue(/register\?code=testinvitecode/);
  });
});

test.describe('Register — email required and verification result', () => {
  test('marks email as required and validates non-empty email', async ({ page }) => {
    await page.route('**/api/auth/invites/*', async (route) => {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ valid: true, expires_at: null }) });
    });
    await page.goto('/register?code=testcode');
    await expect(page.locator('#email')).toHaveAttribute('required', '');
    await expect(page.locator('label[for="email"]')).not.toContainText('optional');
    await page.fill('#username', 'newuser');
    await page.fill('#password', 'password123');
    await page.fill('#confirm_password', 'password123');
    await page.evaluate(() => {
      const form = document.getElementById('register-form')!;
      form.dispatchEvent(new Event('submit', { cancelable: true, bubbles: true }));
    });
    await expect(page.locator('#error')).toBeVisible();
    await expect(page.locator('#error')).toContainText('Email is required.');
  });

  test('prefills and locks email when invite has recipient_email', async ({ page }) => {
    await page.route('**/api/auth/invites/*', async (route) => {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ valid: true, recipient_email: 'invitee@example.com' }) });
    });
    await page.goto('/register?code=testcode');
    await expect(page.locator('#email')).toHaveValue('invitee@example.com');
    await expect(page.locator('#email')).toHaveJSProperty('readOnly', true);
    await expect(page.locator('#email-hint')).toBeVisible();
    await expect(page.locator('#email-hint')).toContainText('invitee@example.com');
  });

  test('successful registration shows verification sent notice and does not redirect', async ({ page }) => {
    await page.route('**/api/auth/invites/*', async (route) => {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ valid: true, recipient_email: 'invitee@example.com' }) });
    });
    let registerBody: Record<string, unknown> = {};
    await page.route('**/api/auth/register', async (route) => {
      registerBody = JSON.parse(route.request().postData() || '{}');
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'ok', user_id: 7, email_verified: false, email_verification_sent: true }) });
    });
    await page.goto('/register?code=testcode');
    await expect(page.locator('#email')).toHaveValue('invitee@example.com');
    await page.fill('#username', 'invitee');
    await page.fill('#password', 'password123');
    await page.fill('#confirm_password', 'password123');
    await page.click('#register-form button[type="submit"]');

    await expect(page.locator('#result')).toBeVisible();
    await expect(page.locator('#result-alert')).toHaveClass(/auth-alert--success/);
    await expect(page.locator('#result-alert')).toContainText('verification link');
    await expect(page.locator('#result-alert')).toContainText('invitee@example.com');
    await expect(page.locator('#result a.btn')).toHaveAttribute('href', '/');
    await expect(page.locator('#register-form')).toHaveClass(/d-none/);
    await expect(page).toHaveURL(/\/register\?code=testcode/);
    expect(registerBody.email).toBe('invitee@example.com');
    expect(registerBody.code).toBe('testcode');
  });

  test('registration warning shown when verification email fails to send', async ({ page }) => {
    await page.route('**/api/auth/invites/*', async (route) => {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ valid: true }) });
    });
    await page.route('**/api/auth/register', async (route) => {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ status: 'ok', user_id: 7, email_verified: false, email_verification_sent: false, email_verification_error: 'SMTP not configured' }),
      });
    });
    await page.goto('/register?code=testcode');
    await page.fill('#username', 'invitee');
    await page.fill('#email', 'invitee@example.com');
    await page.fill('#password', 'password123');
    await page.fill('#confirm_password', 'password123');
    await page.click('#register-form button[type="submit"]');

    await expect(page.locator('#result')).toBeVisible();
    await expect(page.locator('#result-alert')).toHaveClass(/auth-alert--warning/);
    await expect(page.locator('#result-alert')).toContainText('could not send');
    await expect(page.locator('#result-alert')).toContainText('SMTP not configured');
    await expect(page.locator('#result a.btn')).toBeVisible();
  });

  test('registration errors remain visible on the form', async ({ page }) => {
    await page.route('**/api/auth/invites/*', async (route) => {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ valid: true }) });
    });
    await page.route('**/api/auth/register', async (route) => {
      await route.fulfill({ status: 400, contentType: 'application/json', body: JSON.stringify({ error: 'Invite code already used' }) });
    });
    await page.goto('/register?code=testcode');
    await page.fill('#username', 'invitee');
    await page.fill('#email', 'invitee@example.com');
    await page.fill('#password', 'password123');
    await page.fill('#confirm_password', 'password123');
    await page.click('#register-form button[type="submit"]');

    await expect(page.locator('#error')).toBeVisible();
    await expect(page.locator('#error')).toContainText('Invite code already used');
    await expect(page.locator('#register-form')).not.toHaveClass(/d-none/);
    await expect(page.locator('#result')).toHaveClass(/d-none/);
  });
});

test.describe('Verify email page', () => {
  test('missing token shows error and login link without posting', async ({ page }) => {
    let posts = 0;
    await page.route('**/api/auth/verify-email', async (route) => {
      posts++;
      await route.fulfill({ status: 400, contentType: 'application/json', body: JSON.stringify({ error: 'Invalid or expired verification token' }) });
    });
    await page.goto('/verify-email');
    await expect(page.locator('#error')).toBeVisible();
    await expect(page.locator('#error')).toContainText('missing its token');
    await expect(page.locator('#verify-form')).toHaveClass(/d-none/);
    await expect(page.locator('#back-login a')).toHaveAttribute('href', '/login');
    await expect(page.locator('#back-login')).toBeVisible();
    await page.waitForTimeout(200);
    expect(posts).toBe(0);
  });

  test('shows Confirm email button and only posts after click', async ({ page }) => {
    let posts = 0;
    let postedToken = '';
    await page.route('**/api/auth/verify-email', async (route) => {
      posts++;
      const body = JSON.parse(route.request().postData() || '{}');
      postedToken = body.token || '';
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ status: 'verified', email: 'user@example.com', confirmation_email_sent: true }),
      });
    });
    await page.goto('/verify-email?token=test-token');
    await expect(page.locator('#auth-title')).toHaveText('Confirm your email');
    await expect(page.locator('#verify-submit')).toBeVisible();
    await page.waitForTimeout(200);
    expect(posts).toBe(0);

    await page.click('#verify-submit');
    await expect(page.locator('#result')).toBeVisible();
    await expect(page.locator('#result-alert')).toHaveClass(/auth-alert--success/);
    await expect(page.locator('#result-alert')).toContainText('user@example.com');
    await expect(page.locator('#result-alert')).toContainText('confirmation email has been sent');
    await expect(page.locator('#auth-title')).toHaveText('Email verified');
    expect(posts).toBe(1);
    expect(postedToken).toBe('test-token');
    await expect(page.locator('#result a.btn')).toHaveAttribute('href', '/');
    await expect(page.locator('#result a', { hasText: 'Go to sign in' })).toHaveAttribute('href', '/login');
  });

  test('warns when confirmation email fails', async ({ page }) => {
    await page.route('**/api/auth/verify-email', async (route) => {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ status: 'verified', email: 'user@example.com', confirmation_email_sent: false, confirmation_email_error: 'SMTP offline' }),
      });
    });
    await page.goto('/verify-email?token=test-token');
    await page.click('#verify-submit');
    await expect(page.locator('#result-alert')).toHaveClass(/auth-alert--warning/);
    await expect(page.locator('#result-alert')).toContainText('could not be sent');
    await expect(page.locator('#result-alert')).toContainText('SMTP offline');
  });

  test('invalid or expired token error is shown gracefully', async ({ page }) => {
    await page.route('**/api/auth/verify-email', async (route) => {
      await route.fulfill({ status: 400, contentType: 'application/json', body: JSON.stringify({ error: 'Invalid or expired verification token' }) });
    });
    await page.goto('/verify-email?token=bad-token');
    await page.click('#verify-submit');
    await expect(page.locator('#error')).toBeVisible();
    await expect(page.locator('#error')).toContainText('Invalid or expired verification token');
    await expect(page.locator('#verify-form')).toHaveClass(/d-none/);
    await expect(page.locator('#result')).toHaveClass(/d-none/);
    await expect(page.locator('#back-login a')).toBeVisible();
  });
});

test.describe('Mobile — settings email invites', () => {
  test.use({ viewport: { width: 390, height: 844 } });

  test('email and invite fields fit without horizontal overflow', async ({ page }) => {
    await setupBaseMocks(page);
    await page.goto('/');
    await waitForDashboard(page);
    await page.click('#btn-mobile-tabs');
    await page.click('#drawer-tab-settings');
    await expect(page.locator('#tab-settings')).toHaveClass(/active/);
    await page.waitForFunction(() => {
      const el = document.getElementById('s-smtp-host') as HTMLInputElement | null;
      return el && el.value !== '';
    }, { timeout: 10000 });
    await expect(page.locator('#s-smtp-host')).toBeVisible();
    await expect(page.locator('#invite-email')).toBeVisible();
    const overflow = await page.evaluate(() => ({
      scrollW: document.documentElement.scrollWidth,
      clientW: document.documentElement.clientWidth,
    }));
    expect(overflow.scrollW).toBeLessThanOrEqual(overflow.clientW + 1);
  });
});
