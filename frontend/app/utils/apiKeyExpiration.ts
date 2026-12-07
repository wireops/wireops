export function parseApiKeyExpiration(value: string): string | undefined {
  if (!value) return undefined
  const expiration = new Date(value)
  if (!Number.isFinite(expiration.getTime()) || expiration.getTime() <= Date.now()) {
    throw new Error('Choose a future expiration date')
  }
  return expiration.toISOString()
}
