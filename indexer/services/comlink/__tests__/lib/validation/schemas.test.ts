import { validationResult } from 'express-validator';
import {
  CheckSignInSchema,
  CheckTurnkeyOtpInitSchema,
  CheckTurnkeyOtpLoginSchema,
  CheckTurnkeyOtpVerifySchema,
} from '../../../src/lib/validation/schemas';
import { RequestMethod, SigninMethod } from '../../../src/types';
import { getQueryString, sendRequestToApp } from '../../helpers/helpers';
import { schemaTestApp } from './helpers';
import request from 'supertest';
import config from '../../../src/config';
import {
  testConstants,
  MAX_PARENT_SUBACCOUNTS,
  CHILD_SUBACCOUNT_MULTIPLIER,
} from '@dydxprotocol-indexer/postgres';

describe('schemas', () => {
  describe('CheckSignInSchema magicLink', () => {
    const errorsFor = async (magicLink: string, signinMethod: string = SigninMethod.EMAIL) => {
      const req: any = {
        body: {
          signinMethod,
          userEmail: 'user@example.com',
          targetPublicKey: 'target-public-key',
          magicLink,
        },
      };
      await Promise.all(CheckSignInSchema.map((chain) => chain.run(req)));
      return validationResult(req).array().map((e) => e.msg);
    };

    it('accepts a link on the allowed origin', async () => {
      expect(await errorsFor('https://dydx.trade/?token')).toEqual([]);
    });

    it('rejects a link outside the allowed origin before any limiter runs', async () => {
      expect(await errorsFor('https://example.com/?token')).toContain('Invalid magic link template');
    });

    it('does not check the link for other sign-in methods, which do not use it', async () => {
      expect(await errorsFor('https://example.com/?token', SigninMethod.SOCIAL))
        .not.toContain('Invalid magic link template');
    });
  });

  describe('CheckSignInSchema signinMethod', () => {
    const errorsFor = async (signinMethod: unknown) => {
      const req: any = {
        body: {
          signinMethod,
          userEmail: 'user@example.com',
          targetPublicKey: 'target-public-key',
        },
      };
      await Promise.all(CheckSignInSchema.map((chain) => chain.run(req)));
      return validationResult(req).array().map((e) => `${e.param}: ${e.msg}`);
    };
    const notAMethod: string[] = ['signinMethod: Must be one of: social, passkey, email'];

    it.each([
      SigninMethod.EMAIL,
      SigninMethod.SOCIAL,
      SigninMethod.PASSKEY,
    ])('accepts %s', async (signinMethod: string) => {
      expect(await errorsFor(signinMethod)).toEqual([]);
    });

    it.each([
      ['a list of one method', [SigninMethod.EMAIL]],
      ['a list of methods', [SigninMethod.SOCIAL, SigninMethod.EMAIL]],
      ['an object', { method: SigninMethod.EMAIL }],
      ['another string', 'sms'],
      ['nothing', undefined],
    ])('rejects %s', async (_name: string, signinMethod: unknown) => {
      expect(await errorsFor(signinMethod)).toEqual(notAMethod);
    });
  });

  describe('Turnkey OTP schemas', () => {
    const runSchema = async (chains: any[], body: Record<string, unknown>) => {
      const req: any = { body };
      await Promise.all(chains.map((chain) => chain.run(req)));
      return validationResult(req).array().map((e) => e.msg);
    };

    const validSig = {
      scheme: 'CLIENT_SIGNATURE_SCHEME_API_P256',
      publicKey: '02abcdef',
      message: '{"type":"USAGE_TYPE_LOGIN"}',
      signature: '3045022100abcdef',
    };

    it('validates CheckTurnkeyOtpInitSchema', async () => {
      expect(await runSchema(CheckTurnkeyOtpInitSchema, { userEmail: 'user@example.com' })).toEqual(
        [],
      );
      expect(await runSchema(CheckTurnkeyOtpInitSchema, { userEmail: 'bad-email' })).toContain(
        'Must be a valid email address',
      );
      expect(
        await runSchema(CheckTurnkeyOtpInitSchema, { userEmail: ['user@example.com'] }),
      ).toContain('Must be a valid email address');
    });

    it('validates CheckTurnkeyOtpVerifySchema', async () => {
      expect(
        await runSchema(CheckTurnkeyOtpVerifySchema, {
          otpId: 'otp-1',
          encryptedOtpBundle: 'bundle-1',
        }),
      ).toEqual([]);
      expect(
        await runSchema(CheckTurnkeyOtpVerifySchema, {
          otpId: '   ',
          encryptedOtpBundle: 'bundle-1',
        }),
      ).toContain('otpId must be a non-empty string');
      expect(
        await runSchema(CheckTurnkeyOtpVerifySchema, {
          otpId: 'otp-1',
          encryptedOtpBundle: ['bundle-1'],
        }),
      ).toContain('encryptedOtpBundle must be a non-empty string');
    });

    it('validates CheckTurnkeyOtpLoginSchema', async () => {
      expect(
        await runSchema(CheckTurnkeyOtpLoginSchema, {
          verificationToken: 'jwt-token',
          publicKey: '03aabbcc',
          clientSignature: validSig,
        }),
      ).toEqual([]);

      expect(
        await runSchema(CheckTurnkeyOtpLoginSchema, {
          verificationToken: 'jwt-token',
          publicKey: '03aabbcc',
          clientSignature: validSig,
          signupClientSignature: validSig,
        }),
      ).toEqual([]);

      expect(
        await runSchema(CheckTurnkeyOtpLoginSchema, {
          verificationToken: 'jwt-token',
          publicKey: '03aabbcc',
          clientSignature: { ...validSig, scheme: 'WRONG_SCHEME' },
        }),
      ).toContain('clientSignature.scheme must be CLIENT_SIGNATURE_SCHEME_API_P256');

      expect(
        await runSchema(CheckTurnkeyOtpLoginSchema, {
          verificationToken: 'jwt-token',
          publicKey: '03aabbcc',
          clientSignature: validSig,
          signupClientSignature: {},
        }),
      ).toContain('signupClientSignature.scheme must be CLIENT_SIGNATURE_SCHEME_API_P256');

      expect(
        await runSchema(CheckTurnkeyOtpLoginSchema, {
          verificationToken: 'jwt-token',
          publicKey: '03aabbcc',
          clientSignature: [],
        }),
      ).toContain('clientSignature must be an object');
    });
  });

  const positiveNonInteger: number = 3.2;
  const negativeInteger: number = -1;
  const zeroInteger: number = 0;
  const defaultSubaccountNumber: number = testConstants.defaultSubaccount.subaccountNumber;
  const defaultAddress: string = testConstants.defaultSubaccount.address;
  describe('CheckSubaccountSchema', () => {
    it.each([
      [
        'missingaddress',
        { subaccountNumber: defaultSubaccountNumber },
        'address',
        'address must be a valid dydx address',
      ],
      [
        'missing subaccountNumber',
        { address: defaultAddress },
        'subaccountNumber',
        'subaccountNumber must be a non-negative integer less than 128001',
      ],
      [
        'non-integer subaccountNumber',
        { address: defaultAddress, subaccountNumber: positiveNonInteger },
        'subaccountNumber',
        'subaccountNumber must be a non-negative integer less than 128001',
      ],
      [
        'negative subaccountNumber',
        { address: defaultAddress, subaccountNumber: negativeInteger },
        'subaccountNumber',
        'subaccountNumber must be a non-negative integer less than 128001',
      ],
      [
        'subaccountNumber greater than maximum subaccount number',
        {
          address: defaultAddress,
          subaccountNumber: MAX_PARENT_SUBACCOUNTS * CHILD_SUBACCOUNT_MULTIPLIER + 1,
        },
        'subaccountNumber',
        'subaccountNumber must be a non-negative integer less than 128001',
      ],
    ])('Returns 400 when validation fails: %s', async (
      _reason: string,
      queryParams: {
        address?: string,
        subaccountNumber?: number,
      },
      fieldWithError: string,
      expectedErrorMsg: string,
    ) => {
      const response: request.Response = await sendRequestToApp({
        type: RequestMethod.GET,
        path: `/v4/check-subaccount-schema?${getQueryString(queryParams)}`,
        expressApp: schemaTestApp,
        expectedStatus: 400,
      });

      expect(response.body).toEqual(expect.objectContaining({
        errors: expect.arrayContaining([
          expect.objectContaining({
            param: fieldWithError,
            msg: expectedErrorMsg,
          }),
        ]),
      }));
    });
  });

  describe('CheckLimitAndCreatedBeforeSchema', () => {
    it.each([
      [
        'non-integer limit',
        {
          limit: positiveNonInteger,
        },
        'limit',
        `limit must be a positive integer that is not greater than max: ${config.API_LIMIT_V4}`,
      ],
      [
        'limit equals 0',
        {
          limit: zeroInteger,
        },
        'limit',
        `limit must be a positive integer that is not greater than max: ${config.API_LIMIT_V4}`,
      ],
      [
        'negative limit',
        {
          limit: negativeInteger,
        },
        'limit',
        `limit must be a positive integer that is not greater than max: ${config.API_LIMIT_V4}`,
      ],
      [
        'limit > API LIMIT',
        {
          limit: config.API_LIMIT_V4 + 1,
        },
        'limit',
        `limit must be a positive integer that is not greater than max: ${config.API_LIMIT_V4}`,
      ],
      [
        'createdBeforeOrAt is not an ISO8601 formatted string',
        {
          createdBeforeOrAt: '0:0:0:0',
        },
        'createdBeforeOrAt',
        'Invalid value',
      ],
      [
        'negative createdBeforeOrAtHeight',
        {
          createdBeforeOrAtHeight: negativeInteger,
        },
        'createdBeforeOrAtHeight',
        'createdBeforeOrAtHeight must be a non-negative integer',
      ],
    ])('Returns 400 when validation fails: %s', async (
      _reason: string,
      queryParams: {
        limit?: number,
        createdBeforeOrAt?: string,
        createdBeforeOrAtHeight?: number,
      },
      fieldWithError: string,
      expectedErrorMsg: string,
    ) => {
      const response: request.Response = await sendRequestToApp({
        type: RequestMethod.GET,
        path: `/v4/check-limit-and-created-before-schema?${getQueryString(queryParams)}`,
        expressApp: schemaTestApp,
        expectedStatus: 400,
      });

      expect(response.body).toEqual(expect.objectContaining({
        errors: expect.arrayContaining([
          expect.objectContaining({
            param: fieldWithError,
            msg: expectedErrorMsg,
          }),
        ]),
      }));
    });
  });

  describe('CheckPaginationSchema offset ceiling', () => {
    it('allows a page/limit combination exactly at MAX_PAGINATION_OFFSET', async () => {
      const limit: number = 1000;
      const page: number = config.MAX_PAGINATION_OFFSET / limit + 1;

      await sendRequestToApp({
        type: RequestMethod.GET,
        path: `/v4/check-pagination-schema?${getQueryString({ page, limit })}`,
        expressApp: schemaTestApp,
        expectedStatus: 200,
      });
    });

    it('rejects a page/limit combination past MAX_PAGINATION_OFFSET, without leaking the offset or threshold values', async () => {
      const limit: number = 1000;
      const page: number = config.MAX_PAGINATION_OFFSET / limit + 2;
      const expectedOffset: number = (page - 1) * limit;

      const response: request.Response = await sendRequestToApp({
        type: RequestMethod.GET,
        path: `/v4/check-pagination-schema?${getQueryString({ page, limit })}`,
        expressApp: schemaTestApp,
        expectedStatus: 400,
      });

      expect(response.body).toEqual(expect.objectContaining({
        errors: expect.arrayContaining([
          expect.objectContaining({
            param: 'page',
            // The message should name the check (a debugging clue for us) but must not disclose
            // the computed offset or the numeric MAX_PAGINATION_OFFSET threshold to the caller.
            msg: expect.stringContaining('exceeds MAX_PAGINATION_OFFSET'),
          }),
        ]),
      }));
      const msg: string = response.body.errors.find(
        (error: { param: string }) => error.param === 'page',
      ).msg;
      expect(msg).not.toContain(String(expectedOffset));
      expect(msg).not.toContain(String(config.MAX_PAGINATION_OFFSET));
    });

    it('rejects a deep page using the default limit when no limit is provided', async () => {
      const page: number = Math.floor(config.MAX_PAGINATION_OFFSET / config.API_LIMIT_V4) + 2;

      const response: request.Response = await sendRequestToApp({
        type: RequestMethod.GET,
        path: `/v4/check-pagination-schema?${getQueryString({ page })}`,
        expressApp: schemaTestApp,
        expectedStatus: 400,
      });

      expect(response.body).toEqual(expect.objectContaining({
        errors: expect.arrayContaining([
          expect.objectContaining({
            param: 'page',
          }),
        ]),
      }));
    });

    it('does not report an offset error for shallow pagination', async () => {
      await sendRequestToApp({
        type: RequestMethod.GET,
        path: `/v4/check-pagination-schema?${getQueryString({ page: 2, limit: 100 })}`,
        expressApp: schemaTestApp,
        expectedStatus: 200,
      });
    });

    it('rejects a duplicate `page` query key instead of silently passing (HTTP parameter pollution)', async () => {
      // Express/qs parses a repeated query key into an array (req.query.page = ['1', '999999999']).
      // `isInt` only validates the array's first element ('1', a valid page), so without an
      // explicit non-scalar check this would otherwise slip through both `isInt` and the offset
      // check below (Number(['1','999999999']) is NaN, which the offset guard used to treat as
      // "some other validator will catch it").
      const response: request.Response = await sendRequestToApp({
        type: RequestMethod.GET,
        path: '/v4/check-pagination-schema?page=1&page=999999999&limit=1000',
        expressApp: schemaTestApp,
        expectedStatus: 400,
      });

      expect(response.body).toEqual(expect.objectContaining({
        errors: expect.arrayContaining([
          expect.objectContaining({
            param: 'page',
            msg: 'page must be a single integer value, not a list or object',
          }),
        ]),
      }));
    });
  });
});
