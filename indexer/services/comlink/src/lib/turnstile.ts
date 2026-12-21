import { createHash } from 'crypto';

import { logger, stats } from '@dydxprotocol-indexer/base';
import express from 'express';
import fetch from 'node-fetch';

import { isRateLimitStoreReady, turnstileTokenLimiter } from '../caches/rate-limiters';
import config from '../config';
import { create4xxResponse } from './helpers';
import { logStoreError } from './rate-limit';

const SITEVERIFY_URL: string = 'https://challenges.cloudflare.com/turnstile/v0/siteverify';

// The characters and the longest length of a token Cloudflare issues. Anything else is refused
// here, so the only field of the siteverify request that a client controls cannot make that
// request malformed or large.
const TOKEN_PATTERN: RegExp = /^[A-Za-z0-9._-]{1,2048}$/;

// Siteverify error codes that blame this service's secret key or Cloudflare, not the token. Any
// other code refuses the token, `bad-request` included: a client must not be able to get past the
// check by sending something Cloudflare cannot parse.
const NOT_THE_TOKEN_ERROR_CODES: string[] = [
  'missing-input-secret',
  'invalid-input-secret',
  'internal-error',
];

export enum TurnstileResult {
  VALID = 'valid',
  // The request has no token.
  MISSING = 'missing',
  // The token is not one Cloudflare issues, Cloudflare refused it (it is expired, already used or
  // for another widget), or it was solved on a page that is not one of ours.
  INVALID = 'invalid',
  // The token was sent here before.
  REPLAYED = 'replayed',
  // The token could not be checked: Cloudflare did not answer, or refused the secret key.
  ERROR = 'error',
}

// Surrounding whitespace, such as the newline a secret store can add, is not part of the key.
// Cloudflare refuses a key that has it, and then no token can be checked.
function getSecretKey(): string {
  return config.TURNSTILE_SECRET_KEY.trim();
}

/**
 * Throws if tokens are to be enforced but cannot be checked. Enforcing without a key could only
 * refuse every sign-in email or none, so comlink does not start like that.
 */
export function assertTurnstileConfig(): void {
  if (config.TURNSTILE_ENFORCED && getSecretKey() === '') {
    throw new Error('TURNSTILE_ENFORCED is set but TURNSTILE_SECRET_KEY is empty');
  }
}
assertTurnstileConfig();

/**
 * Records the token as used and returns whether it was used before.
 *
 * Cloudflare refuses a used token only once the first use has spread through its network, so
 * requests that send one token close together can all pass there. This check is atomic.
 *
 * While the store is down no token counts as replayed, and single use is left to Cloudflare:
 * like the rate limits on these routes, it fails open so that users can still sign in.
 */
async function isReplay(token: string): Promise<boolean> {
  try {
    // Checked first because a call to a store that is not ready can take the whole timeout.
    if (!isRateLimitStoreReady()) {
      throw new Error('Rate-limit store not ready');
    }
    // The hash, so that the store holds no usable token.
    await turnstileTokenLimiter.consume(createHash('sha256').update(token).digest('hex'));
    return false;
  } catch (reject) {
    if (!(reject instanceof Error)) {
      return true;
    }
    stats.increment(`${config.SERVICE_NAME}.rate_limit_store_error`, 1, {
      key_prefix: turnstileTokenLimiter.keyPrefix,
    });
    logStoreError(turnstileTokenLimiter.keyPrefix, reject);
    return false;
  }
}

// Whether `hostname`, the page the token was solved on, is one of TURNSTILE_ALLOWED_HOSTNAMES or
// a subdomain of one. `*` in the list allows every hostname.
function isAllowedHostname(hostname: unknown): boolean {
  const allowed: string[] = config.TURNSTILE_ALLOWED_HOSTNAMES
    .split(',')
    // Subdomains are included, so `*.name` means the same as `name`.
    .map((name: string) => name.trim().toLowerCase().replace(/^\*\./, ''))
    .filter((name: string) => name !== '');
  if (allowed.includes('*')) {
    return true;
  }
  if (typeof hostname !== 'string') {
    return false;
  }
  const lowerHostname: string = hostname.toLowerCase();
  return allowed.some(
    (name: string) => lowerHostname === name || lowerHostname.endsWith(`.${name}`),
  );
}

/**
 * Checks a Turnstile token, with Cloudflare unless it is refused here first. A token is valid
 * once, for 5 minutes. Never throws.
 */
export async function verifyTurnstileToken(token: unknown): Promise<TurnstileResult> {
  if (token === undefined || token === null || token === '') {
    return TurnstileResult.MISSING;
  }
  if (typeof token !== 'string' || !TOKEN_PATTERN.test(token)) {
    return TurnstileResult.INVALID;
  }
  if (await isReplay(token)) {
    return TurnstileResult.REPLAYED;
  }

  try {
    // `remoteip` is optional and left out: a client can reach the widget and this API from
    // different addresses (IPv4 and IPv6).
    const response = await fetch(SITEVERIFY_URL, {
      method: 'POST',
      headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
      body: new URLSearchParams({
        secret: getSecretKey(),
        response: token,
      }).toString(),
      // Covers the response body too.
      timeout: config.TURNSTILE_VERIFY_TIMEOUT_MS,
    });
    const body = await response.json() as {
      success?: unknown,
      hostname?: unknown,
      'error-codes'?: unknown,
    } | null;
    if (body?.success === true) {
      if (isAllowedHostname(body.hostname)) {
        return TurnstileResult.VALID;
      }
      logger.warning({
        at: 'turnstile#verifyTurnstileToken',
        message: 'Turnstile token was solved on a hostname that is not allowed',
        hostname: body.hostname,
      });
      return TurnstileResult.INVALID;
    }
    const errorCodes: unknown[] = Array.isArray(body?.['error-codes']) ? body!['error-codes'] : [];
    if (
      body?.success === false &&
      !errorCodes.some((code: unknown) => NOT_THE_TOKEN_ERROR_CODES.includes(code as string))
    ) {
      return TurnstileResult.INVALID;
    }
    logger.error({
      at: 'turnstile#verifyTurnstileToken',
      message: 'Turnstile could not check a token',
      status: response.status,
      errorCodes,
    });
  } catch (error) {
    logger.error({
      at: 'turnstile#verifyTurnstileToken',
      message: 'Turnstile verification request failed',
      error: error instanceof Error ? error.message : error,
    });
  }
  return TurnstileResult.ERROR;
}

/**
 * Checks the `turnstileToken` of the request body, on the requests `applies` selects. With
 * TURNSTILE_ENFORCED, a request whose token is missing, invalid or replayed is refused with a 400
 * of type TURNSTILE_ERROR; otherwise the result is only counted.
 *
 * A token that could not be checked lets the request through: refusing would keep every user from
 * signing in by email whenever Cloudflare has trouble, which a bot cannot cause. A wrong secret
 * key has the same effect, so alert on the `error` result.
 *
 * Register it after validation, so that a request refused there does not use up its token.
 */
export function turnstileMiddleware(
  route: string,
  applies: (req: express.Request) => boolean = () => true,
) {
  return async (
    req: express.Request,
    res: express.Response,
    next: express.NextFunction,
  ) => {
    if (getSecretKey() === '' || !applies(req)) {
      return next();
    }

    const result: TurnstileResult = await verifyTurnstileToken(req.body?.turnstileToken);
    const enforced: boolean = config.TURNSTILE_ENFORCED;
    stats.increment(`${config.SERVICE_NAME}.turnkey_turnstile`, 1, {
      route,
      result,
      enforced: String(enforced),
    });

    if (enforced && result === TurnstileResult.MISSING) {
      return create4xxResponse(res, 'turnstileToken is required', 400, {
        type: 'TURNSTILE_ERROR',
      });
    }
    if (enforced && (result === TurnstileResult.INVALID || result === TurnstileResult.REPLAYED)) {
      return create4xxResponse(
        res,
        'turnstileToken is invalid or expired, please complete the challenge again',
        400,
        { type: 'TURNSTILE_ERROR' },
      );
    }
    return next();
  };
}
