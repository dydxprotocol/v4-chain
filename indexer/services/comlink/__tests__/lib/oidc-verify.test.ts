import { jwtVerify } from 'jose';

import config from '../../src/config';
import { verifyOidcToken } from '../../src/lib/turnkey-helpers';

jest.mock('jose', () => ({
  ...jest.requireActual('jose'),
  jwtVerify: jest.fn(),
}));

const mockedJwtVerify = jwtVerify as unknown as jest.Mock;

describe('verifyOidcToken', () => {
  const original = {
    GOOGLE_OAUTH_CLIENT_IDS: config.GOOGLE_OAUTH_CLIENT_IDS,
    APPLE_OAUTH_CLIENT_IDS: config.APPLE_OAUTH_CLIENT_IDS,
    APPLE_SERVICE_ID: config.APPLE_SERVICE_ID,
  };

  beforeEach(() => {
    mockedJwtVerify.mockReset();
    config.GOOGLE_OAUTH_CLIENT_IDS = 'client-a.apps.googleusercontent.com, client-b.apps.googleusercontent.com';
    config.APPLE_OAUTH_CLIENT_IDS = '';
    config.APPLE_SERVICE_ID = 'com.dydx.service';
  });

  afterAll(() => {
    config.GOOGLE_OAUTH_CLIENT_IDS = original.GOOGLE_OAUTH_CLIENT_IDS;
    config.APPLE_OAUTH_CLIENT_IDS = original.APPLE_OAUTH_CLIENT_IDS;
    config.APPLE_SERVICE_ID = original.APPLE_SERVICE_ID;
  });

  it('rejects an unsupported provider without calling jwtVerify', async () => {
    await expect(verifyOidcToken('facebook', 'token')).rejects.toThrow(
      'Unsupported social sign-in provider: facebook',
    );
    expect(mockedJwtVerify).not.toHaveBeenCalled();
  });

  it('fails closed when no audience is configured for the provider', async () => {
    config.GOOGLE_OAUTH_CLIENT_IDS = '';
    await expect(verifyOidcToken('google', 'token')).rejects.toThrow('Social sign-in is not available');
    expect(mockedJwtVerify).not.toHaveBeenCalled();
  });

  it('pins the Google issuer and configured audiences, and lowercases the email', async () => {
    mockedJwtVerify.mockResolvedValue({
      payload: { email: 'User@Example.com', email_verified: true, sub: 'google-sub-1' },
    });

    const claims = await verifyOidcToken('google', 'token');

    expect(mockedJwtVerify).toHaveBeenCalledWith('token', expect.anything(), {
      issuer: ['https://accounts.google.com', 'accounts.google.com'],
      audience: ['client-a.apps.googleusercontent.com', 'client-b.apps.googleusercontent.com'],
    });
    expect(claims).toEqual({ email: 'user@example.com', emailVerified: true, sub: 'google-sub-1' });
  });

  it('treats an Apple string "true" email_verified as verified and falls back to APPLE_SERVICE_ID', async () => {
    mockedJwtVerify.mockResolvedValue({
      payload: { email: 'a@b.co', email_verified: 'true', sub: 'apple-sub-1' },
    });

    const claims = await verifyOidcToken('apple', 'token');

    expect(mockedJwtVerify).toHaveBeenCalledWith('token', expect.anything(), {
      issuer: 'https://appleid.apple.com',
      audience: ['com.dydx.service'],
    });
    expect(claims.emailVerified).toBe(true);
  });

  it('reports emailVerified false when the claim is missing', async () => {
    mockedJwtVerify.mockResolvedValue({ payload: { email: 'a@b.co', sub: 'sub' } });
    const claims = await verifyOidcToken('google', 'token');
    expect(claims.emailVerified).toBe(false);
  });

  it('wraps a verification failure (bad signature, wrong aud/iss, expired)', async () => {
    mockedJwtVerify.mockRejectedValue(new Error('unexpected "aud" claim value'));
    await expect(verifyOidcToken('google', 'token')).rejects.toThrow(
      'Invalid google token: unexpected "aud" claim value',
    );
  });
});
