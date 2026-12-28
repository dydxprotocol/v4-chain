import {
  SignJWT, generateKeyPair, exportJWK, createLocalJWKSet, type JWK,
} from 'jose';

import config from '../../src/config';
import { verifyOidcToken } from '../../src/lib/turnkey-helpers';

// Unlike oidc-verify.test.ts (which mocks jwtVerify), this exercises the REAL jose verification.
// verifyOidcToken builds its provider JWKS via createRemoteJWKSet at import; replace it with a
// resolver backed by a locally generated key so signature/issuer/audience checks run for real,
// with no network. A genuinely-signed token for the wrong audience, issuer, or key must still be
// rejected — the exact class the bypass relied on.
let mockLocalJwks: (protectedHeader: unknown, token: unknown) => Promise<unknown>;
jest.mock('jose', () => {
  const actual = jest.requireActual('jose');
  return {
    ...actual,
    createRemoteJWKSet: () => (
      (protectedHeader: unknown, token: unknown) => mockLocalJwks(protectedHeader, token)
    ),
  };
});

describe('verifyOidcToken (real signature / issuer / audience)', () => {
  const GOOGLE_AUD = 'real-dydx-client.apps.googleusercontent.com';
  const GOOGLE_ISS = 'https://accounts.google.com';
  let privateKey: CryptoKey;
  let originalGoogleClientIds: string;

  beforeAll(async () => {
    const kp = await generateKeyPair('RS256', { extractable: true });
    privateKey = kp.privateKey as CryptoKey;
    const jwk: JWK = await exportJWK(kp.publicKey);
    jwk.kid = 'test-key';
    jwk.alg = 'RS256';
    mockLocalJwks = createLocalJWKSet({ keys: [jwk] }) as typeof mockLocalJwks;

    originalGoogleClientIds = config.GOOGLE_OAUTH_CLIENT_IDS;
    config.GOOGLE_OAUTH_CLIENT_IDS = GOOGLE_AUD;
  });

  afterAll(() => {
    config.GOOGLE_OAUTH_CLIENT_IDS = originalGoogleClientIds;
  });

  const sign = async (
    aud: string,
    opts: { iss?: string, signWith?: CryptoKey, email?: string } = {},
  ): Promise<string> => new SignJWT({ email: opts.email ?? 'user@dydx.exchange', email_verified: true })
    .setProtectedHeader({ alg: 'RS256', kid: 'test-key' })
    .setIssuer(opts.iss ?? GOOGLE_ISS)
    .setAudience(aud)
    .setSubject('google-sub-1')
    .setIssuedAt()
    .setExpirationTime('1h')
    .sign(opts.signWith ?? privateKey);

  it('accepts a correctly signed token minted for our audience', async () => {
    const token = await sign(GOOGLE_AUD);
    const claims = await verifyOidcToken('google', token);
    expect(claims.email).toBe('user@dydx.exchange');
    expect(claims.emailVerified).toBe(true);
  });

  it('rejects a real, correctly signed token minted for a DIFFERENT audience', async () => {
    const token = await sign('attacker-client.apps.googleusercontent.com', { email: 'victim@dydx.exchange' });
    await expect(verifyOidcToken('google', token)).rejects.toThrow(/Invalid google token/);
  });

  it('rejects a token from a self-run issuer even when it carries our audience', async () => {
    const token = await sign(GOOGLE_AUD, { iss: 'https://evil.trycloudflare.com' });
    await expect(verifyOidcToken('google', token)).rejects.toThrow(/Invalid google token/);
  });

  it('rejects a token signed by a key that is not in the JWKS', async () => {
    const other = await generateKeyPair('RS256', { extractable: true });
    const token = await sign(GOOGLE_AUD, { signWith: other.privateKey as CryptoKey });
    await expect(verifyOidcToken('google', token)).rejects.toThrow(/Invalid google token/);
  });
});
