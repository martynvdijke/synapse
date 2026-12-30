# Invite Email + Email Verification Design

Date: 2026-12-30
Status: Approved

## Goal

Admins can email invite codes/links to invitees, invitees receive a verification email after registering, and a final confirmation email is sent once their email is verified. Accounts and Authelia users remain usable immediately (soft verification) per user choice.

## SMTP configuration

- New encrypted settings: `smtp_enabled`, `smtp_host`, `smtp_port`, `smtp_security` (`starttls`/`tls`/`none`), `smtp_username`, `smtp_password`, `smtp_from_email`, `smtp_from_name`, `public_url`.
- Env fallbacks: `SMTP_ENABLED`, `SMTP_HOST`, `SMTP_PORT`, `SMTP_SECURITY`, `SMTP_USERNAME`, `SMTP_PASSWORD`, `SMTP_FROM_EMAIL`, `SMTP_FROM_NAME`, `PUBLIC_URL`.
- Password is masked in API responses and encrypted at rest like other secrets.
- Settings UI exposes the fields plus a "Send test email" action that emails the current user.

## Invite emails

- `POST /api/invites` accepts optional `email` (recipient email), stored on the invite with `email_sent_at`.
- When recipient email is present, Synapse sends the invite link `/register?code=...` immediately. Creation still succeeds if sending fails; response includes `email_sent` and `email_error`.
- Add `POST /api/invites/:id/send-email` (admin) to resend for active invites with a recipient email.
- Invite list/UI shows recipient email, sent state, and a send/resend action.
- If the invite has a recipient email, registration must use the same email (case-insensitive). Invite info endpoint returns `recipient_email` for prefilling.

## Registration, verification, and confirmation

- `/api/auth/register` requires a valid email and returns `email_verification_sent` / `email_verification_error`; local account, Authelia user, and auto-login remain immediate.
- `admin_users` gains `email_verified` (existing accounts and OIDC/admin-created accounts are verified; invite-created accounts start unverified).
- `email_verifications` stores SHA-256 token hashes, user/email, expiry (7 days), and `verified_at`.
- After registration send a verification email linking to `/verify-email?token=...`.
- `GET /verify-email` serves a public page; `POST /api/auth/verify-email` consumes the token, marks the user verified, and sends the final confirmation email. Invalid/expired tokens return 400.
- `POST /api/auth/verify-email/resend` (authenticated, including local sessions) resends a verification link for the current user's unverified email.
- `/api/auth/me` and admin user responses include `email_verified`.

## Deployment

- Public Nginx/Authelia bypass for `/verify-email` and `/api/auth/verify-email` alongside invite registration paths.
- Live Synapse env uses the existing homelab Gmail SMTP account and `PUBLIC_URL=https://synapse.vandijke.xyz`.
