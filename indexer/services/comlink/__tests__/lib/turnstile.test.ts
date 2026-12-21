import { stats } from '@dydxprotocol-indexer/base';
import express from 'express';
import fetch from 'node-fetch';
import request from 'supertest';

import config from '../../src/config';
import {
  assertTurnstileConfig,
  turnstileMiddleware,
  TurnstileResult,
  verifyTurnstileToken,
} from '../../src/lib/turnstile';

jest.mock('node-fetch');

const mockFetch = fetch as jest.MockedFunction<typeof fetch>;

const SECRET_KEY: string = 'test-secret-key';

function siteverifyAnswers(body: unknown, status: number = 200): void {
  mockFetch.mockResolvedValue({
    ok: status >= 200 && status < 300,
    status,
    json: () => Promise.resolve(body),
  } as any);
}

describe('turnstile', () => {
  const initialConfig = {
    TURNSTILE_SECRET_KEY: config.TURNSTILE_SECRET_KEY,
    TURNSTILE_ENFORCED: config.TURNSTILE_ENFORCED,
    TURNSTILE_VERIFY_TIMEOUT_MS: config.TURNSTILE_VERIFY_TIMEOUT_MS,
  };

  beforeEach(() => {
    config.TURNSTILE_SECRET_KEY = SECRET_KEY;
    // Any call a test does not expect counts as a failed check, and none reaches the network.
    mockFetch.mockRejectedValue(new Error('unexpected request'));
  });

  afterEach(() => {
    Object.assign(config, initialConfig);
    jest.restoreAllMocks();
  });

  describe('verifyTurnstileToken', () => {
    it.each([undefined, null, ''])('reports %p as missing without asking Cloudflare', async (
      token: unknown,
    ) => {
      expect(await verifyTurnstileToken(token)).toEqual(TurnstileResult.MISSING);
      expect(mockFetch).not.toHaveBeenCalled();
    });

    it.each([
      ['a number', 12345],
      ['a list', ['token']],
      ['an object', { token: 'token' }],
      ['a token longer than Cloudflare issues', 'x'.repeat(2049)],
    ])('reports %s as invalid without asking Cloudflare', async (
      _name: string,
      token: unknown,
    ) => {
      expect(await verifyTurnstileToken(token)).toEqual(TurnstileResult.INVALID);
      expect(mockFetch).not.toHaveBeenCalled();
    });

    it('sends the secret key and the token to siteverify', async () => {
      config.TURNSTILE_VERIFY_TIMEOUT_MS = 1_234;
      siteverifyAnswers({ success: true, 'error-codes': [] });

      expect(await verifyTurnstileToken('a token&with=reserved characters'))
        .toEqual(TurnstileResult.VALID);

      expect(mockFetch).toHaveBeenCalledTimes(1);
      const [url, options] = mockFetch.mock.calls[0];
      expect(url).toEqual('https://challenges.cloudflare.com/turnstile/v0/siteverify');
      expect(options).toEqual({
        method: 'POST',
        headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
        body: expect.any(String),
        timeout: 1_234,
      });
      expect(Object.fromEntries(new URLSearchParams(options!.body as string))).toEqual({
        secret: SECRET_KEY,
        response: 'a token&with=reserved characters',
      });
    });

    it('accepts a token of the longest length Cloudflare issues', async () => {
      siteverifyAnswers({ success: true });

      expect(await verifyTurnstileToken('x'.repeat(2048))).toEqual(TurnstileResult.VALID);
    });

    it.each([
      ['invalid-input-response'],
      ['timeout-or-duplicate'],
      ['missing-input-response'],
      ['a-code-added-later'],
    ])('reports a token refused with %s as invalid', async (code: string) => {
      siteverifyAnswers({ success: false, 'error-codes': [code] });

      expect(await verifyTurnstileToken('token')).toEqual(TurnstileResult.INVALID);
    });

    it.each([
      ['an empty list', { success: false, 'error-codes': [] }],
      ['no list', { success: false }],
    ])('reports a token refused with %s of error codes as invalid', async (
      _name: string,
      body: unknown,
    ) => {
      siteverifyAnswers(body);

      expect(await verifyTurnstileToken('token')).toEqual(TurnstileResult.INVALID);
    });

    it('reports a token refused with a 400 as invalid', async () => {
      siteverifyAnswers({ success: false, 'error-codes': ['invalid-input-response'] }, 400);

      expect(await verifyTurnstileToken('token')).toEqual(TurnstileResult.INVALID);
    });

    it.each([
      ['missing-input-secret'],
      ['invalid-input-secret'],
      ['bad-request'],
      ['internal-error'],
    ])('reports %s as an error, not as an invalid token', async (code: string) => {
      siteverifyAnswers({ success: false, 'error-codes': [code] });

      expect(await verifyTurnstileToken('token')).toEqual(TurnstileResult.ERROR);
    });

    it('reports an error when one of several codes does not blame the token', async () => {
      siteverifyAnswers({
        success: false,
        'error-codes': ['invalid-input-response', 'internal-error'],
      });

      expect(await verifyTurnstileToken('token')).toEqual(TurnstileResult.ERROR);
    });

    it.each([
      ['null', null],
      ['an object without success', {}],
      ['a success that is not a boolean', { success: 'true' }],
      ['a string', 'ok'],
    ])('reports an error when the answer is %s', async (_name: string, body: unknown) => {
      siteverifyAnswers(body);

      expect(await verifyTurnstileToken('token')).toEqual(TurnstileResult.ERROR);
    });

    it('reports an error when the answer is not JSON', async () => {
      mockFetch.mockResolvedValue({
        ok: false,
        status: 502,
        json: () => Promise.reject(new SyntaxError('Unexpected token < in JSON')),
      } as any);

      expect(await verifyTurnstileToken('token')).toEqual(TurnstileResult.ERROR);
    });

    it('reports an error when the request fails or times out', async () => {
      mockFetch.mockRejectedValue(new Error('network timeout'));

      expect(await verifyTurnstileToken('token')).toEqual(TurnstileResult.ERROR);
    });
  });

  describe('turnstileMiddleware', () => {
    let increment: jest.SpyInstance;

    // Answers 200 when the request gets past the middleware.
    function post(
      body: object,
      applies?: (req: express.Request) => boolean,
    ): request.Test {
      const app = express()
        .use(express.json())
        .post(
          '/send-email',
          turnstileMiddleware('test_route', applies),
          (_req: express.Request, res: express.Response) => res.send({ reached: true }),
        );
      return request(app).post('/send-email').send(body);
    }

    function expectCounted(result: TurnstileResult, enforced: boolean): void {
      expect(increment).toHaveBeenCalledWith('comlink.turnkey_turnstile', 1, {
        route: 'test_route',
        result,
        enforced: String(enforced),
      });
    }

    beforeEach(() => {
      increment = jest.spyOn(stats, 'increment');
    });

    describe('without a secret key', () => {
      beforeEach(() => {
        config.TURNSTILE_SECRET_KEY = '';
      });

      it('checks and counts nothing', async () => {
        await post({ turnstileToken: 'token' }).expect(200, { reached: true });
        await post({}).expect(200, { reached: true });

        expect(mockFetch).not.toHaveBeenCalled();
        expect(increment).not.toHaveBeenCalled();
      });
    });

    describe('when not enforced', () => {
      it('lets a request without a token through and counts it', async () => {
        await post({}).expect(200, { reached: true });

        expect(mockFetch).not.toHaveBeenCalled();
        expectCounted(TurnstileResult.MISSING, false);
      });

      it('lets a request with an invalid token through and counts it', async () => {
        siteverifyAnswers({ success: false, 'error-codes': ['invalid-input-response'] });

        await post({ turnstileToken: 'token' }).expect(200, { reached: true });

        expectCounted(TurnstileResult.INVALID, false);
      });

      it('counts a valid token', async () => {
        siteverifyAnswers({ success: true });

        await post({ turnstileToken: 'token' }).expect(200, { reached: true });

        expectCounted(TurnstileResult.VALID, false);
      });
    });

    describe('when enforced', () => {
      beforeEach(() => {
        config.TURNSTILE_ENFORCED = true;
      });

      it('refuses a request without a token', async () => {
        const response = await post({ userEmail: 'user@gmail.com' }).expect(400);

        expect(response.body).toEqual({
          errors: [{ type: 'TURNSTILE_ERROR', msg: 'turnstileToken is required' }],
        });
        expect(mockFetch).not.toHaveBeenCalled();
        expectCounted(TurnstileResult.MISSING, true);
      });

      it('refuses a request with an empty token', async () => {
        await post({ turnstileToken: '' }).expect(400);

        expectCounted(TurnstileResult.MISSING, true);
      });

      it('refuses a request whose token Cloudflare refuses', async () => {
        siteverifyAnswers({ success: false, 'error-codes': ['timeout-or-duplicate'] });

        const response = await post({ turnstileToken: 'used-token' }).expect(400);

        expect(response.body).toEqual({
          errors: [{
            type: 'TURNSTILE_ERROR',
            msg: 'turnstileToken is invalid or expired, please complete the challenge again',
          }],
        });
        expectCounted(TurnstileResult.INVALID, true);
      });

      it('refuses a token that is not a string without asking Cloudflare', async () => {
        await post({ turnstileToken: ['token'] }).expect(400);

        expect(mockFetch).not.toHaveBeenCalled();
        expectCounted(TurnstileResult.INVALID, true);
      });

      it('lets a request with a valid token through', async () => {
        siteverifyAnswers({ success: true });

        await post({ turnstileToken: 'token' }).expect(200, { reached: true });

        expect(mockFetch).toHaveBeenCalledTimes(1);
        expectCounted(TurnstileResult.VALID, true);
      });

      it.each([
        ['does not answer', () => mockFetch.mockRejectedValue(new Error('network timeout'))],
        [
          'reports an internal error',
          () => siteverifyAnswers({ success: false, 'error-codes': ['internal-error'] }, 500),
        ],
        [
          'refuses the secret key',
          () => siteverifyAnswers({ success: false, 'error-codes': ['invalid-input-secret'] }),
        ],
      ])('lets the request through when Cloudflare %s', async (
        _name: string,
        setUp: () => void,
      ) => {
        setUp();

        await post({ turnstileToken: 'token' }).expect(200, { reached: true });

        expectCounted(TurnstileResult.ERROR, true);
      });

      it('skips a request it does not apply to', async () => {
        await post({}, () => false).expect(200, { reached: true });

        expect(mockFetch).not.toHaveBeenCalled();
        expect(increment).not.toHaveBeenCalled();
      });

      it('checks a request it applies to', async () => {
        await post({ kind: 'email' }, (req: express.Request) => req.body.kind === 'email')
          .expect(400);
      });
    });
  });

  describe('assertTurnstileConfig', () => {
    it('throws when enforced without a secret key', () => {
      config.TURNSTILE_ENFORCED = true;
      config.TURNSTILE_SECRET_KEY = '';

      expect(() => assertTurnstileConfig())
        .toThrow('TURNSTILE_ENFORCED is set but TURNSTILE_SECRET_KEY is empty');
    });

    it.each([
      ['neither is set', false, ''],
      ['only a secret key is set', false, SECRET_KEY],
      ['enforced with a secret key', true, SECRET_KEY],
    ])('passes when %s', (_name: string, enforced: boolean, secretKey: string) => {
      config.TURNSTILE_ENFORCED = enforced;
      config.TURNSTILE_SECRET_KEY = secretKey;

      expect(() => assertTurnstileConfig()).not.toThrow();
    });
  });
});
