import i18n from '@/i18n'

interface ApiError {
  response?: { data?: { error?: string; retry_after?: number } }
}

export function errorCode(err: unknown): string | undefined {
  return (err as ApiError)?.response?.data?.error
}

/** Localized text for a refusal from any endpoint that asks for a code. */
export function secondFactorError(err: unknown, code = ''): string {
  const { t } = i18n.global
  const data = (err as ApiError)?.response?.data
  const seconds = data?.retry_after ?? 60
  switch (data?.error) {
    case 'invalid_code':
      return isAuthenticatorCode(code) ? t('login.totp.errorCode') : t('login.totp.errorRecovery')
    case 'totp_required':
      return t('login.totp.errorRequired')
    case 'challenge_invalid':
      return t('login.totp.errorChallenge')
    case 'totp_locked':
      return t('login.totp.errorLocked', { seconds })
    case 'rate_limited':
      return t('login.totp.errorRate', { seconds })
    case 'wrong_password':
      return t('login.totp.errorPassword')
    default:
      return (err as ApiError)?.response ? t('login.totp.errorFailed') : t('login.errorNetwork')
  }
}

export function isAuthenticatorCode(code: string): boolean {
  // Same separators as the server drops, so "123-456" and "123 456" both do.
  return /^\d{6}$/.test(code.replace(/[\s-]/g, ''))
}
