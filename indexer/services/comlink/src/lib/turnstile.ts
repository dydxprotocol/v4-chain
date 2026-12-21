import { logger, stats } from '@dydxprotocol-indexer/base';
import express from 'express';
import fetch from 'node-fetch';

import config from '../config';
import { create4xxResponse } from './helpers';

const SITEVERIFY_URL: string = 'https://challenges.cloudflare.com/turnstile/v0/siteverify';
const MAX_TOKEN_LENGTH: number = 2048;

// Siteverify error codes that blame this service's request or Cloudflare, not the token.
const NOT_THE_TOKEN_ERROR_CODES: string[] = [
  'missing-input-secret',
  'invalid-input-secret',
  'bad-request',
  'internal-error',
];

export enum TurnstileResult {
  VALID = 'valid',
  // The request has no token.
  MISSING = 'missing',
  // Cloudflare refused the token: it is malformed, expired, already used or for another widget.
  INVALID = 'invalid',
  // The token could not be checked: Cloudflare did not answer, or refused this service's request.
  ERROR = 'error',
}

/**
 * Throws if tokens are to be enforced but cannot be checked. Enforcing without a key could only
 * refuse every sign-in email or none, so comlink does not start like that.
 */
export function assertTurnstileConfig(): void {
  if (config.TURNSTILE_ENFORCED && !config.TURNSTILE_SECRET_KEY) {
    throw new Error('TURNSTILE_ENFORCED is set but TURNSTILE_SECRET_KEY is empty');
  }
}
assertTurnstileConfig();

/**
 * Checks a Turnstile token with Cloudflare. A token is valid once, for 5 minutes. Never throws.
 */
export async function verifyTurnstileToken(token: unknown): Promise<TurnstileResult> {
  if (token === undefined || token === null || token === '') {
    return TurnstileResult.MISSING;
  }
  if (typeof token !== 'string' || token.length > MAX_TOKEN_LENGTH) {
    return TurnstileResult.INVALID;
  }

  try {
    // `remoteip` is optional and left out: a client can reach the widget and this API from
    // different addresses (IPv4 and IPv6).
    const response = await fetch(SITEVERIFY_URL, {
      method: 'POST',
      headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
      body: new URLSearchParams({
        secret: config.TURNSTILE_SECRET_KEY,
        response: token,
      }).toString(),
      // Covers the response body too.
      timeout: config.TURNSTILE_VERIFY_TIMEOUT_MS,
    });
    const body = await response.json() as { success?: unknown, 'error-codes'?: unknown } | null;
    if (body?.success === true) {
      return TurnstileResult.VALID;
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
 * TURNSTILE_ENFORCED, a request whose token is missing or invalid is refused with a 400 of type
 * TURNSTILE_ERROR; otherwise the result is only counted.
 *
 * A token that could not be checked lets the request through: refusing would keep every user from
 * signing in by email whenever Cloudflare has trouble, which a bot cannot cause.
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
    if (!config.TURNSTILE_SECRET_KEY || !applies(req)) {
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
    if (enforced && result === TurnstileResult.INVALID) {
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
