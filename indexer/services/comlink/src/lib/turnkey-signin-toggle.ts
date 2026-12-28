import { stats } from '@dydxprotocol-indexer/base';
import express from 'express';

import config from '../config';
import { SigninMethod } from '../types';

/**
 * The Turnkey sign-in methods an operator has turned off through TURNKEY_SIGNIN_DISABLED_METHODS,
 * as a lower-cased set. Read per request so the switch takes effect without a redeploy. Empty
 * means every method is enabled.
 */
function disabledSigninMethods(): Set<string> {
  return new Set(
    config.TURNKEY_SIGNIN_DISABLED_METHODS
      .split(',')
      .map((method: string) => method.trim().toLowerCase())
      .filter((method: string) => method.length > 0),
  );
}

/**
 * Whether a Turnkey sign-in method may run: sign-in has to be turned on globally
 * (TURNKEY_SIGNIN_ENABLED, off by default) and the method must not be in the disabled list.
 */
export function isSigninMethodEnabled(method: SigninMethod): boolean {
  return config.TURNKEY_SIGNIN_ENABLED && !disabledSigninMethods().has(method);
}

/**
 * Refuses a Turnkey sign-in request that an operator has turned off, answering 503 without calling
 * Turnkey. Sign-in is off by default (TURNKEY_SIGNIN_ENABLED), and a single method can be turned
 * off while the rest stay on through TURNKEY_SIGNIN_DISABLED_METHODS. Both are read per request, so
 * a change takes effect without a redeploy.
 *
 * `method` is the sign-in method the route serves, or a function that reads it from the request,
 * since /signin carries the method in its body. When the method cannot be determined, only the
 * global switch is applied, so schema validation still owns rejecting an unknown method.
 *
 * Register it before the work a route does, so a refused request costs nothing downstream.
 */
export function signinMethodEnabled(
  method: SigninMethod | ((req: express.Request) => SigninMethod | undefined),
) {
  return (
    req: express.Request,
    res: express.Response,
    next: express.NextFunction,
  ): express.Response | void => {
    const resolved: SigninMethod | undefined = typeof method === 'function'
      ? method(req)
      : method;
    const allowed: boolean = resolved === undefined
      ? config.TURNKEY_SIGNIN_ENABLED
      : isSigninMethodEnabled(resolved);
    if (allowed) {
      return next();
    }
    stats.increment(`${config.SERVICE_NAME}.turnkey_signin_disabled`, 1, {
      method: resolved ?? 'unknown',
    });
    return res.status(503).json({
      errors: [{
        msg: resolved !== undefined
          ? `Turnkey ${resolved} sign-in is temporarily unavailable`
          : 'Turnkey sign-in is temporarily unavailable',
        type: 'SIGNIN_DISABLED',
      }],
    });
  };
}
