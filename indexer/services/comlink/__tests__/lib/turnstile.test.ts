import { createHash, randomBytes } from 'crypto';

import { stats } from '@dydxprotocol-indexer/base';
import express from 'express';
import fetch from 'node-fetch';
import request from 'supertest';

import { ratelimitRedis, turnstileTokenLimiter } from '../../src/caches/rate-limiters';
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
const TOKEN: string = '0.aToken-with_every.kind-of_character';
const STORE_ERROR_METRIC: [string, number, object] = [
  'comlink.rate_limit_store_error',
  1,
  { key_prefix: 'comlink/turnstile_token' },
];

function siteverifyAnswers(body: unknown, status: number = 200): void {
  mockFetch.mockResolvedValue({
    ok: status >= 200 && status < 300,
    status,
    json: () => Promise.resolve(body),
  } as any);
}

// Cloudflare accepts the token, as solved on `hostname`. No argument is a hostname of ours;
// `undefined` is an answer with no hostname.
function siteverifyAccepts(...hostname: [unknown?]): void {
  siteverifyAnswers({
    success: true,
    'error-codes': [],
    ...(hostname.length === 0 ? { hostname: 'dydx.trade' } : { hostname: hostname[0] }),
  });
}

// The secret key of the last siteverify request.
function sentSecretKey(): string | null {
  const [, options] = mockFetch.mock.calls[mockFetch.mock.calls.length - 1];
  return new URLSearchParams(options!.body as string).get('secret');
}

describe('turnstile', () => {
  const initialConfig = {
    TURNSTILE_SECRET_KEY: config.TURNSTILE_SECRET_KEY,
    TURNSTILE_ENFORCED: config.TURNSTILE_ENFORCED,
    TURNSTILE_ALLOWED_HOSTNAMES: config.TURNSTILE_ALLOWED_HOSTNAMES,
    TURNSTILE_VERIFY_TIMEOUT_MS: config.TURNSTILE_VERIFY_TIMEOUT_MS,
  };
  const storeClient: any = ratelimitRedis.client;
  let storeReady: boolean;
  // Records a token as used. By default no token was used before, and the store is not called.
  let consume: jest.SpyInstance;

  beforeEach(() => {
    config.TURNSTILE_SECRET_KEY = SECRET_KEY;
    // Any call a test does not expect counts as a failed check, and none reaches the network.
    mockFetch.mockRejectedValue(new Error('unexpected request'));
    storeReady = storeClient.ready;
    storeClient.ready = true;
    consume = jest.spyOn(turnstileTokenLimiter, 'consume').mockResolvedValue({} as any);
  });

  afterEach(() => {
    storeClient.ready = storeReady;
    Object.assign(config, initialConfig);
    jest.restoreAllMocks();
  });

  describe('verifyTurnstileToken', () => {
    it.each([undefined, null, ''])('reports %p as missing without asking Cloudflare', async (
      token: unknown,
    ) => {
      expect(await verifyTurnstileToken(token)).toEqual(TurnstileResult.MISSING);
      expect(consume).not.toHaveBeenCalled();
      expect(mockFetch).not.toHaveBeenCalled();
    });

    it.each([
      ['a number', 12345],
      ['a list', [TOKEN]],
      ['an object', { token: TOKEN }],
      ['a token longer than Cloudflare issues', 'x'.repeat(2049)],
      ['a token of the longest length in characters outside ASCII', '\u4e2d'.repeat(2048)],
      ['a token with a character outside ASCII', `${TOKEN}\u00e9`],
      ['a token with a space', 'a token'],
      ['a token with a line break at the end', `${TOKEN}\n`],
      ['a token with a line break inside', 'a\r\ntoken'],
      ['a token with a null character', 'a\u0000token'],
      ['a token with form separators', 'token&secret=other'],
      ['a token with a percent escape', 'token%00'],
      ['a token with a plus', 'a+token'],
      ['a token with a slash', 'a/token'],
    ])('reports %s as invalid without asking Cloudflare or using up a token', async (
      _name: string,
      token: unknown,
    ) => {
      expect(await verifyTurnstileToken(token)).toEqual(TurnstileResult.INVALID);
      expect(consume).not.toHaveBeenCalled();
      expect(mockFetch).not.toHaveBeenCalled();
    });

    it('sends the secret key and the token to siteverify', async () => {
      config.TURNSTILE_VERIFY_TIMEOUT_MS = 1_234;
      config.TURNSTILE_SECRET_KEY = 'secret&with=reserved characters';
      siteverifyAccepts();

      expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.VALID);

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
        secret: 'secret&with=reserved characters',
        response: TOKEN,
      });
    });

    it.each([
      ['a trailing newline', `${SECRET_KEY}\n`],
      ['a trailing carriage return and newline', `${SECRET_KEY}\r\n`],
      ['surrounding spaces', `  ${SECRET_KEY} `],
    ])('sends a secret key configured with %s without it', async (
      _name: string,
      configured: string,
    ) => {
      config.TURNSTILE_SECRET_KEY = configured;
      siteverifyAccepts();

      expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.VALID);
      expect(sentSecretKey()).toEqual(SECRET_KEY);
    });

    it('accepts a token of the longest length Cloudflare issues', async () => {
      siteverifyAccepts();

      expect(await verifyTurnstileToken('x'.repeat(2048))).toEqual(TurnstileResult.VALID);
    });

    it.each([
      ['invalid-input-response'],
      ['timeout-or-duplicate'],
      ['missing-input-response'],
      ['bad-request'],
      ['a-code-added-later'],
    ])('reports a token refused with %s as invalid', async (code: string) => {
      siteverifyAnswers({ success: false, 'error-codes': [code] });

      expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.INVALID);
    });

    it.each([
      ['an empty list', { success: false, 'error-codes': [] }],
      ['no list', { success: false }],
    ])('reports a token refused with %s of error codes as invalid', async (
      _name: string,
      body: unknown,
    ) => {
      siteverifyAnswers(body);

      expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.INVALID);
    });

    it.each([
      ['invalid-input-response'],
      ['bad-request'],
    ])('reports a token refused with a 400 and %s as invalid', async (code: string) => {
      siteverifyAnswers({ success: false, 'error-codes': [code] }, 400);

      expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.INVALID);
    });

    it.each([
      ['missing-input-secret'],
      ['invalid-input-secret'],
      ['internal-error'],
    ])('reports %s as an error, not as an invalid token', async (code: string) => {
      siteverifyAnswers({ success: false, 'error-codes': [code] });

      expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.ERROR);
    });

    it('reports an error when one of several codes does not blame the token', async () => {
      siteverifyAnswers({
        success: false,
        'error-codes': ['invalid-input-response', 'internal-error'],
      });

      expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.ERROR);
    });

    it.each([
      ['null', null],
      ['an object without success', {}],
      ['a success that is not a boolean', { success: 'true', hostname: 'dydx.trade' }],
      ['a string', 'ok'],
    ])('reports an error when the answer is %s', async (_name: string, body: unknown) => {
      siteverifyAnswers(body);

      expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.ERROR);
    });

    it('reports an error when the answer is not JSON', async () => {
      mockFetch.mockResolvedValue({
        ok: false,
        status: 502,
        json: () => Promise.reject(new SyntaxError('Unexpected token < in JSON')),
      } as any);

      expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.ERROR);
    });

    it('reports an error when the request fails or times out', async () => {
      mockFetch.mockRejectedValue(new Error('network timeout'));

      expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.ERROR);
    });

    describe('hostname', () => {
      it.each([
        'dydx.trade',
        'DYDX.Trade',
        'app.dydx.trade',
        'a.b.dydx.trade',
      ])('accepts a token solved on %s by default', async (hostname: string) => {
        siteverifyAccepts(hostname);

        expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.VALID);
      });

      it.each([
        ['another site', 'example.com'],
        ['a name that ends like ours', 'notdydx.trade'],
        ['a name that starts like ours', 'dydx.trade.example.com'],
        ['no hostname', undefined],
        ['a hostname that is not a string', ['dydx.trade']],
        ['an empty hostname', ''],
      ])('reports a token solved on %s as invalid', async (_name: string, hostname: unknown) => {
        siteverifyAccepts(hostname);

        expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.INVALID);
      });

      it('uses the configured list', async () => {
        config.TURNSTILE_ALLOWED_HOSTNAMES = ' App.Example.com, ,other.io ';

        for (const hostname of ['app.example.com', 'other.io', 'sub.other.io']) {
          siteverifyAccepts(hostname);
          expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.VALID);
        }
        for (const hostname of ['example.com', 'dydx.trade']) {
          siteverifyAccepts(hostname);
          expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.INVALID);
        }
      });

      it.each(['*', 'dydx.trade, * '])('accepts every hostname when the list is %p', async (
        list: string,
      ) => {
        config.TURNSTILE_ALLOWED_HOSTNAMES = list;

        siteverifyAccepts('example.com');
        expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.VALID);
        siteverifyAccepts(undefined);
        expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.VALID);
      });

      it.each(['', ' , '])('accepts no hostname when the list is %p', async (list: string) => {
        config.TURNSTILE_ALLOWED_HOSTNAMES = list;

        siteverifyAccepts('dydx.trade');
        expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.INVALID);
      });

      it('reads *.name as the name and its subdomains, not as every hostname', async () => {
        config.TURNSTILE_ALLOWED_HOSTNAMES = '*.dydx.trade';

        for (const hostname of ['app.dydx.trade', 'dydx.trade']) {
          siteverifyAccepts(hostname);
          expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.VALID);
        }
        siteverifyAccepts('example.com');
        expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.INVALID);
      });
    });

    describe('replay', () => {
      it('records the hash of the token before asking Cloudflare', async () => {
        const order: string[] = [];
        consume.mockImplementation(() => {
          order.push('record');
          return Promise.resolve({});
        });
        mockFetch.mockImplementation(() => {
          order.push('siteverify');
          return Promise.reject(new Error('network timeout'));
        });

        await verifyTurnstileToken(TOKEN);

        expect(order).toEqual(['record', 'siteverify']);
        expect(consume).toHaveBeenCalledTimes(1);
        expect(consume).toHaveBeenCalledWith(createHash('sha256').update(TOKEN).digest('hex'));
      });

      it('reports a token used before as replayed without asking Cloudflare', async () => {
        // As the limiter refuses: with its result, which is not an Error.
        consume.mockRejectedValue({ remainingPoints: 0, msBeforeNext: 120_000 });
        siteverifyAccepts();

        expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.REPLAYED);
        expect(mockFetch).not.toHaveBeenCalled();
      });

      it.each([
        ['is not ready', () => { storeClient.ready = false; }, 0],
        ['fails', () => consume.mockRejectedValue(new Error('READONLY')), 1],
      ])('leaves single use to Cloudflare while the store %s', async (
        _name: string,
        setUp: () => void,
        storeCalls: number,
      ) => {
        const increment = jest.spyOn(stats, 'increment');
        setUp();
        siteverifyAccepts();

        expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.VALID);
        expect(consume).toHaveBeenCalledTimes(storeCalls);
        expect(mockFetch).toHaveBeenCalledTimes(1);
        expect(increment).toHaveBeenCalledWith(...STORE_ERROR_METRIC);

        siteverifyAnswers({ success: false, 'error-codes': ['timeout-or-duplicate'] });
        expect(await verifyTurnstileToken(TOKEN)).toEqual(TurnstileResult.INVALID);
      });

      // These use the rate-limit store of the tests, with a token of their own each run.
      describe('with the store', () => {
        let token: string;

        const ttlOf = (key: string): Promise<number> => new Promise((resolve, reject) => {
          storeClient.ttl(key, (error: Error | null, ttl: number) => (
            error ? reject(error) : resolve(ttl)
          ));
        });

        beforeAll(async () => {
          await ratelimitRedis.connect();
        });

        beforeEach(() => {
          consume.mockRestore();
          token = `0.${randomBytes(24).toString('hex')}`;
          siteverifyAccepts();
        });

        it('lets one of several requests sent together with one token through', async () => {
          const results: TurnstileResult[] = await Promise.all(
            Array.from({ length: 8 }, () => verifyTurnstileToken(token)),
          );

          expect(results.filter((result) => result === TurnstileResult.VALID)).toHaveLength(1);
          expect(results.filter((result) => result === TurnstileResult.REPLAYED)).toHaveLength(7);
          expect(mockFetch).toHaveBeenCalledTimes(1);
        });

        it('refuses a token again later, and not another token', async () => {
          expect(await verifyTurnstileToken(token)).toEqual(TurnstileResult.VALID);
          expect(await verifyTurnstileToken(token)).toEqual(TurnstileResult.REPLAYED);
          expect(await verifyTurnstileToken(token)).toEqual(TurnstileResult.REPLAYED);
          expect(await verifyTurnstileToken(`${token}0`)).toEqual(TurnstileResult.VALID);
          expect(mockFetch).toHaveBeenCalledTimes(2);
        });

        it('refuses again a token that Cloudflare refused or could not check', async () => {
          mockFetch.mockRejectedValue(new Error('network timeout'));
          expect(await verifyTurnstileToken(token)).toEqual(TurnstileResult.ERROR);

          siteverifyAccepts();
          expect(await verifyTurnstileToken(token)).toEqual(TurnstileResult.REPLAYED);
        });

        it('keeps the hash, not the token, for as long as a token lives', async () => {
          await verifyTurnstileToken(token);

          const hash: string = createHash('sha256').update(token).digest('hex');
          const ttl: number = await ttlOf(`comlink/turnstile_token:${hash}`);
          expect(ttl).toBeGreaterThan(290);
          expect(ttl).toBeLessThanOrEqual(300);
          // -2: there is no such key.
          expect(await ttlOf(`comlink/turnstile_token:${token}`)).toEqual(-2);
        });
      });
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

    describe.each([
      ['no secret key', ''],
      ['a secret key of whitespace', ' \n'],
    ])('with %s', (_name: string, secretKey: string) => {
      beforeEach(() => {
        config.TURNSTILE_SECRET_KEY = secretKey;
      });

      it('checks and counts nothing', async () => {
        await post({ turnstileToken: TOKEN }).expect(200, { reached: true });
        await post({}).expect(200, { reached: true });

        expect(consume).not.toHaveBeenCalled();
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

        await post({ turnstileToken: TOKEN }).expect(200, { reached: true });

        expectCounted(TurnstileResult.INVALID, false);
      });

      it('lets a request with a replayed token through and counts it', async () => {
        consume.mockRejectedValue({ remainingPoints: 0 });

        await post({ turnstileToken: TOKEN }).expect(200, { reached: true });

        expectCounted(TurnstileResult.REPLAYED, false);
      });

      it('counts a valid token', async () => {
        siteverifyAccepts();

        await post({ turnstileToken: TOKEN }).expect(200, { reached: true });

        expectCounted(TurnstileResult.VALID, false);
      });
    });

    describe('when enforced', () => {
      const invalidTokenBody = {
        errors: [{
          type: 'TURNSTILE_ERROR',
          msg: 'turnstileToken is invalid or expired, please complete the challenge again',
        }],
      };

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

      it.each([
        ['a code that blames the token', 'timeout-or-duplicate'],
        ['bad-request', 'bad-request'],
      ])('refuses a request whose token Cloudflare refuses with %s', async (
        _name: string,
        code: string,
      ) => {
        siteverifyAnswers({ success: false, 'error-codes': [code] });

        const response = await post({ turnstileToken: TOKEN }).expect(400);

        expect(response.body).toEqual(invalidTokenBody);
        expectCounted(TurnstileResult.INVALID, true);
      });

      it.each([
        ['is not a string', [TOKEN]],
        ['is not of the characters of a token', '\u4e2d'.repeat(2048)],
      ])('refuses a token that %s without asking Cloudflare', async (
        _name: string,
        turnstileToken: unknown,
      ) => {
        const response = await post({ turnstileToken }).expect(400);

        expect(response.body).toEqual(invalidTokenBody);
        expect(mockFetch).not.toHaveBeenCalled();
        expectCounted(TurnstileResult.INVALID, true);
      });

      it('refuses a token that was used before without asking Cloudflare', async () => {
        consume.mockRejectedValue({ remainingPoints: 0 });
        siteverifyAccepts();

        const response = await post({ turnstileToken: TOKEN }).expect(400);

        expect(response.body).toEqual(invalidTokenBody);
        expect(mockFetch).not.toHaveBeenCalled();
        expectCounted(TurnstileResult.REPLAYED, true);
      });

      it('refuses a token solved on a hostname that is not allowed', async () => {
        siteverifyAccepts('example.com');

        const response = await post({ turnstileToken: TOKEN }).expect(400);

        expect(response.body).toEqual(invalidTokenBody);
        expectCounted(TurnstileResult.INVALID, true);
      });

      it('lets a request with a valid token through', async () => {
        siteverifyAccepts();

        await post({ turnstileToken: TOKEN }).expect(200, { reached: true });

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

        await post({ turnstileToken: TOKEN }).expect(200, { reached: true });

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
    it.each([
      ['no secret key', ''],
      ['a secret key of whitespace', ' \n'],
    ])('throws when enforced with %s', (_name: string, secretKey: string) => {
      config.TURNSTILE_ENFORCED = true;
      config.TURNSTILE_SECRET_KEY = secretKey;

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
