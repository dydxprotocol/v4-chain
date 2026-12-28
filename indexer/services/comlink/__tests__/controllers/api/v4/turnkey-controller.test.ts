import { createHash } from 'crypto';

import { stats } from '@dydxprotocol-indexer/base';
import { dbHelpers, TurnkeyUserCreateObject, TurnkeyUsersTable } from '@dydxprotocol-indexer/postgres';
import { TurnkeyApiClient } from '@turnkey/sdk-server';
import express from 'express';
import { jwtVerify } from 'jose';
import * as nodeFetch from 'node-fetch';
import request from 'supertest';
import { generatePrivateKey, privateKeyToAccount } from 'viem/accounts';

import {
  defaultRateLimiter,
  ratelimitRedis,
  turnkeyIpRateLimiter,
  turnkeyNewSuborgGlobalLimiter,
  turnkeyOtpVerifyRateLimiter,
  turnstileTokenLimiter,
} from '../../../../src/caches/rate-limiters';
import config from '../../../../src/config';
import { TURNKEY_EMAIL_CUSTOMIZATION } from '../../../../src/constants';
import {
  router as turnkeyRouter,
  TurnkeyController,
} from '../../../../src/controllers/api/v4/turnkey-controller';
import { PolicyEngine } from '../../../../src/helpers/policy-engine';
import { TurnkeyError } from '../../../../src/lib/errors';
import {
  extractEmailFromOidcToken,
  parseOtpVerificationToken,
} from '../../../../src/lib/turnkey-helpers';
import { isSigninMethodEnabled } from '../../../../src/lib/turnkey-signin-toggle';
import { isAllowedMagicLink } from '../../../../src/lib/utils';
import { SigninMethod, TurnkeyClientSignature } from '../../../../src/types';

jest.mock('../../../../src/config', () => ({
  ...jest.requireActual('../../../../src/config'),
  MASTER_SIGNER_PUBLIC: '0x1234567890123456789012345678901234567890',
  INDEXER_INTERNAL_IPS: '127.0.0.1',
  TURNKEY_BLOCKED_EMAIL_DOMAINS: 'euploading.com',
  TURNKEY_BLOCK_DISPOSABLE_EMAIL_DOMAINS: true,
  TURNKEY_DISPOSABLE_EMAIL_DOMAIN_EXCEPTIONS: '',
  TURNKEY_LEGACY_EMAIL_SIGNIN_ENABLED: true,
  TURNKEY_BLOCK_EMAIL_ALIASES: true,
  TURNKEY_SIGNIN_ENABLED: true,
  TURNKEY_SIGNIN_DISABLED_METHODS: '',
  TURNSTILE_SECRET_KEY: '',
  TURNSTILE_ENFORCED: false,
  TURNSTILE_ALLOWED_HOSTNAMES: 'dydx.trade',
  TURNSTILE_VERIFY_TIMEOUT_MS: 3_000,
  GOOGLE_OAUTH_CLIENT_IDS: 'test-google-client',
  APPLE_OAUTH_CLIENT_IDS: 'test-apple-client',
}));

// socialSignin verifies the OIDC token via jose.jwtVerify against the provider JWKS. Mock it so
// these tests exercise the sign-in flow without a real signed token. Verification itself is
// covered by oidc-verify.test.ts and oidc-verify-real.test.ts.
jest.mock('jose', () => ({
  ...jest.requireActual('jose'),
  jwtVerify: jest.fn(),
}));

const EMAIL_REFUSED_MESSAGE: string = 'Sign-in emails cannot be sent to this address';
const PLUS_ALIAS_REFUSED_MESSAGE: string = 'Email addresses with a "+" alias cannot be used';

describe('TurnkeyController', () => {
  let mockParentApiClient: TurnkeyApiClient;
  let mockBridgeSenderApiClient: TurnkeyApiClient;
  let mockPolicyEngine: jest.Mocked<PolicyEngine>;
  let controller: TurnkeyController;
  const mockUser: TurnkeyUserCreateObject = {
    suborg_id: 'test-suborg-id',
    email: 'test@gmail.com',
    salt: 'test-salt',
    created_at: new Date().toISOString(),
    evm_address: '0x1234567890123456789012345678901234567890',
    svm_address: 'svm1234567890123456789012345678901234567890',
    dydx_address: 'dydx1234567890123456789012345678901234567890',
  };

  const testPrivateKey = generatePrivateKey();
  const generatedEvmWallet = privateKeyToAccount(testPrivateKey);
  const mockUser2: TurnkeyUserCreateObject = {
    suborg_id: 'test-suborg-id-3',
    email: 'test3@example.com',
    salt: 'test-salt',
    created_at: new Date().toISOString(),
    evm_address: generatedEvmWallet.address,
    svm_address: 'svm1234567890123456789012345678901234567891',
  };

  beforeAll(async () => {
    await dbHelpers.clearData();
    await dbHelpers.migrate();
    mockParentApiClient = {
      createSubOrganization: jest.fn(),
      emailAuth: jest.fn(),
      initOtp: jest.fn(),
      verifyOtp: jest.fn(),
      otpLogin: jest.fn(),
      oauthLogin: jest.fn(),
      getSubOrgIds: jest.fn(),
      getUser: jest.fn(),
      getUsers: jest.fn(),
      updateRootQuorum: jest.fn(),
    } as unknown as TurnkeyApiClient;
    mockBridgeSenderApiClient = {
      createSubOrganization: jest.fn(),
      emailAuth: jest.fn(),
      oauthLogin: jest.fn(),
      getSubOrgIds: jest.fn(),
      getUser: jest.fn(),
      getUsers: jest.fn(),
      updateRootQuorum: jest.fn().mockResolvedValue({}),
      createPolicy: jest.fn().mockResolvedValue({}),
    } as unknown as TurnkeyApiClient;

    // Create mock PolicyEngine
    mockPolicyEngine = {
      configurePolicy: jest.fn().mockResolvedValue(undefined),
      removeSelfFromRootQuorum: jest.fn().mockResolvedValue(undefined),
      getAPIUserId: jest.fn().mockResolvedValue('mock-api-user-id'),
    } as unknown as jest.Mocked<PolicyEngine>;

    controller = new TurnkeyController(mockParentApiClient, mockBridgeSenderApiClient);

    // Replace the private policyEngine property with our mock
    (controller as any).policyEngine = mockPolicyEngine;

    // Default: OIDC token verifies to a verified email. Individual tests can override.
    jest.mocked(jwtVerify).mockResolvedValue({
      payload: { email: 'test@gmail.com', email_verified: true, sub: 'google-sub' },
    } as any);

    await TurnkeyUsersTable.create(mockUser);
    await TurnkeyUsersTable.create(mockUser2);
  });

  afterAll(async () => {
    // No cleanup needed for these tests
    await dbHelpers.clearData();
    await dbHelpers.teardown();
  });

  describe('sign-in kill switch (TURNKEY_SIGNIN_ENABLED / TURNKEY_SIGNIN_DISABLED_METHODS)', () => {
    afterEach(() => {
      (config as any).TURNKEY_SIGNIN_ENABLED = true;
      (config as any).TURNKEY_SIGNIN_DISABLED_METHODS = '';
    });

    it('enables a method only when sign-in is on and the method is not disabled', () => {
      (config as any).TURNKEY_SIGNIN_ENABLED = true;
      (config as any).TURNKEY_SIGNIN_DISABLED_METHODS = ' Social , email ';
      expect(isSigninMethodEnabled(SigninMethod.SOCIAL)).toBe(false);
      expect(isSigninMethodEnabled(SigninMethod.EMAIL)).toBe(false);
      expect(isSigninMethodEnabled(SigninMethod.PASSKEY)).toBe(true);

      (config as any).TURNKEY_SIGNIN_DISABLED_METHODS = '';
      expect(isSigninMethodEnabled(SigninMethod.SOCIAL)).toBe(true);

      // The global switch overrides the per-method list.
      (config as any).TURNKEY_SIGNIN_ENABLED = false;
      expect(isSigninMethodEnabled(SigninMethod.SOCIAL)).toBe(false);
      expect(isSigninMethodEnabled(SigninMethod.PASSKEY)).toBe(false);
    });

    it('refuses sign-in with 503 when TURNKEY_SIGNIN_ENABLED is off (the default)', async () => {
      (config as any).TURNKEY_SIGNIN_ENABLED = false;
      const response = await request(express().use(express.json()).use(turnkeyRouter))
        .post('/signin')
        .send({
          signinMethod: SigninMethod.SOCIAL,
          provider: 'google',
          oidcToken: 'token',
          targetPublicKey: 'target-public-key',
        });
      expect(response.status).toEqual(503);
      expect(response.body.errors[0].type).toEqual('SIGNIN_DISABLED');
    });

    it('refuses a disabled method with 503 while sign-in is on', async () => {
      (config as any).TURNKEY_SIGNIN_ENABLED = true;
      (config as any).TURNKEY_SIGNIN_DISABLED_METHODS = 'social';
      const response = await request(express().use(express.json()).use(turnkeyRouter))
        .post('/signin')
        .send({
          signinMethod: SigninMethod.SOCIAL,
          provider: 'google',
          oidcToken: 'token',
          targetPublicKey: 'target-public-key',
        });
      expect(response.status).toEqual(503);
      expect(response.body.errors[0].type).toEqual('SIGNIN_DISABLED');
    });

    it('refuses GET /appleLoginRedirect when social is disabled', async () => {
      (config as any).TURNKEY_SIGNIN_ENABLED = true;
      (config as any).TURNKEY_SIGNIN_DISABLED_METHODS = 'social';
      const response = await request(express().use(express.json()).use(turnkeyRouter))
        .get('/appleLoginRedirect')
        .query({ state: 'target-public-key', code: 'code' });
      expect(response.status).toEqual(503);
      expect(response.body.errors[0].type).toEqual('SIGNIN_DISABLED');
    });

    it('refuses POST /otp/init when sign-in is off', async () => {
      (config as any).TURNKEY_SIGNIN_ENABLED = false;
      const response = await request(express().use(express.json()).use(turnkeyRouter))
        .post('/otp/init')
        .send({ userEmail: 'test@gmail.com' });
      expect(response.status).toEqual(503);
      expect(response.body.errors[0].type).toEqual('SIGNIN_DISABLED');
    });
  });

  describe('POST /signin', () => {
    describe('Email signin', () => {
      it('should successfully sign in existing user with email', async () => {

        jest.mocked(mockParentApiClient.emailAuth).mockResolvedValue({
          activity: {
            result: {
              emailAuthResult: {
                apiKeyId: 'api-key-id',
                userId: 'user-id',
              },
            },
          },
        } as any);

        const response = await controller.signIn({
          signinMethod: SigninMethod.EMAIL,
          userEmail: 'test@gmail.com',
          targetPublicKey: 'target-public-key',
        });

        expect(response.apiKeyId).toEqual('api-key-id');
        expect(response.userId).toEqual('user-id');
        expect(response.salt).toEqual('test-salt');
      });

      it('should create new user and sign in with email', async () => {
        // No existing user in database
        jest.mocked(mockParentApiClient.createSubOrganization).mockResolvedValue({
          subOrganizationId: 'test-suborg-id-2',
          rootUserIds: ['user-id', 'user-id-2'],
          wallet: {
            addresses: ['0x123', 'svm-address'],
          },
        } as any);
        jest.mocked(mockParentApiClient.emailAuth).mockResolvedValue({
          activity: {
            result: {
              emailAuthResult: {
                apiKeyId: 'api-key-id',
                userId: 'user-id',
              },
            },
          },
        } as any);
        jest.mocked(mockBridgeSenderApiClient.getUser).mockResolvedValue({
          user: { userId: 'user-id', userEmail: 'test2@gmail.com', authenticators: [] },
        } as any);

        const response = await controller.signIn({
          signinMethod: SigninMethod.EMAIL,
          userEmail: 'test2@gmail.com',
          targetPublicKey: 'target-public-key',
        });

        expect(jest.mocked(mockParentApiClient.createSubOrganization)).toHaveBeenCalled();

        // Verify user was created in database
        const createdUser = await TurnkeyUsersTable.findByEmail('test2@gmail.com');
        expect(createdUser).toBeDefined();
        expect(createdUser?.email).toEqual('test2@gmail.com');
        expect(createdUser?.suborg_id).toEqual('test-suborg-id-2');
        expect(createdUser?.evm_address).toEqual('0x123');
        expect(createdUser?.svm_address).toEqual('svm-address');
        expect(createdUser?.salt).toBeDefined();
        expect(response?.apiKeyId).toEqual('api-key-id');
        expect(response?.userId).toEqual('user-id');
        expect(response?.organizationId).toEqual('test-suborg-id-2');
      });

      it('should throw error for invalid email format', async () => {
        await expect(controller.signIn({
          signinMethod: SigninMethod.EMAIL,
          userEmail: 'invalid-email',
          targetPublicKey: 'target-public-key',
        })).rejects.toThrow();
      });

      it('should return the dydx address if it exists', async () => {
        jest.mocked(mockParentApiClient.emailAuth).mockResolvedValue({
          activity: {
            result: {
              emailAuthResult: {
                apiKeyId: 'api-key-id',
                userId: 'user-id',
              },
            },
          },
        } as any);
        const response = await controller.signIn({
          signinMethod: SigninMethod.EMAIL,
          userEmail: 'test@gmail.com',
          targetPublicKey: 'target-public-key',
        });

        expect(response?.dydxAddress).toEqual('dydx1234567890123456789012345678901234567890');
      });

      it('should throw error when required fields are missing', async () => {
        await expect(controller.signIn({
          signinMethod: SigninMethod.EMAIL,
          userEmail: 'test@gmail.com',
        })).rejects.toThrow();
      });

      it('should not create a sub-org when the new sub-org limit refuses', async () => {
        config.RATE_LIMIT_ENABLED = true;
        jest.mocked(mockParentApiClient.createSubOrganization).mockClear();
        const consume = jest.spyOn(turnkeyNewSuborgGlobalLimiter, 'consume')
          .mockRejectedValueOnce(new Error('store down'));
        try {
          await expect(controller.signIn({
            signinMethod: SigninMethod.EMAIL,
            userEmail: 'new-user-capped@gmail.com',
            targetPublicKey: 'target-public-key',
          })).rejects.toThrow(TurnkeyError);
          expect(jest.mocked(mockParentApiClient.createSubOrganization)).not.toHaveBeenCalled();
        } finally {
          consume.mockRestore();
          config.RATE_LIMIT_ENABLED = false;
        }
      });

      it.each([
        ['a reserved test domain', 'new-user@example.com'],
        ['a blocked domain', 'new-user@euploading.com'],
        ['a disposable domain', 'new-user@mailinator.com'],
      ])('refuses a sign-up from %s without a sub-org or an email', async (
        _name: string,
        userEmail: string,
      ) => {
        await expect(controller.signIn({
          signinMethod: SigninMethod.EMAIL,
          userEmail,
          targetPublicKey: 'target-public-key',
        })).rejects.toThrow(EMAIL_REFUSED_MESSAGE);

        expect(jest.mocked(mockParentApiClient.createSubOrganization)).not.toHaveBeenCalled();
        expect(jest.mocked(mockParentApiClient.emailAuth)).not.toHaveBeenCalled();
        expect(await TurnkeyUsersTable.findByEmail(userEmail)).toBeUndefined();
      });

      it('sends no email to an existing user on a blocked domain', async () => {
        await TurnkeyUsersTable.create({
          ...mockUser,
          suborg_id: 'blocked-domain-suborg-id',
          email: 'existing-user@euploading.com',
          evm_address: '0x2234567890123456789012345678901234567890',
          svm_address: 'svm2234567890123456789012345678901234567890',
          dydx_address: undefined,
        });

        await expect(controller.signIn({
          signinMethod: SigninMethod.EMAIL,
          userEmail: 'existing-user@euploading.com',
          targetPublicKey: 'target-public-key',
        })).rejects.toThrow(EMAIL_REFUSED_MESSAGE);

        expect(jest.mocked(mockParentApiClient.emailAuth)).not.toHaveBeenCalled();
      });

      it('still signs in an existing user on a disposable domain', async () => {
        await TurnkeyUsersTable.create({
          ...mockUser,
          suborg_id: 'disposable-domain-suborg-id',
          email: 'existing-user@mailinator.com',
          evm_address: '0x3234567890123456789012345678901234567890',
          svm_address: 'svm3234567890123456789012345678901234567890',
          dydx_address: undefined,
        });
        jest.mocked(mockParentApiClient.emailAuth).mockResolvedValue({
          activity: { result: { emailAuthResult: { apiKeyId: 'api-key-id', userId: 'user-id' } } },
        } as any);

        const response = await controller.signIn({
          signinMethod: SigninMethod.EMAIL,
          userEmail: 'existing-user@mailinator.com',
          targetPublicKey: 'target-public-key',
        });

        expect(response.organizationId).toEqual('disposable-domain-suborg-id');
        expect(jest.mocked(mockParentApiClient.emailAuth)).toHaveBeenCalledTimes(1);
      });

      it('refuses a sign-up from an alias without a sub-org or an email', async () => {
        jest.mocked(mockParentApiClient.createSubOrganization).mockClear();
        jest.mocked(mockParentApiClient.emailAuth).mockClear();

        await expect(controller.signIn({
          signinMethod: SigninMethod.EMAIL,
          userEmail: 'New-User+Alias@gmail.com',
          targetPublicKey: 'target-public-key',
        })).rejects.toThrow(PLUS_ALIAS_REFUSED_MESSAGE);

        expect(jest.mocked(mockParentApiClient.createSubOrganization)).not.toHaveBeenCalled();
        expect(jest.mocked(mockParentApiClient.emailAuth)).not.toHaveBeenCalled();
        expect(await TurnkeyUsersTable.findByEmail('new-user+alias@gmail.com')).toBeUndefined();
      });

      it('still signs in an existing user who signed up with an alias', async () => {
        await TurnkeyUsersTable.create({
          ...mockUser,
          suborg_id: 'alias-suborg-id',
          email: 'existing-user+alias@gmail.com',
          evm_address: '0x6234567890123456789012345678901234567890',
          svm_address: 'svm6234567890123456789012345678901234567890',
          dydx_address: undefined,
        });
        jest.mocked(mockParentApiClient.createSubOrganization).mockClear();
        jest.mocked(mockParentApiClient.emailAuth).mockClear();
        jest.mocked(mockParentApiClient.emailAuth).mockResolvedValue({
          activity: { result: { emailAuthResult: { apiKeyId: 'api-key-id', userId: 'user-id' } } },
        } as any);

        const response = await controller.signIn({
          signinMethod: SigninMethod.EMAIL,
          userEmail: 'Existing-User+Alias@gmail.com',
          targetPublicKey: 'target-public-key',
        });

        expect(response.organizationId).toEqual('alias-suborg-id');
        expect(jest.mocked(mockParentApiClient.createSubOrganization)).not.toHaveBeenCalled();
        expect(jest.mocked(mockParentApiClient.emailAuth)).toHaveBeenCalledTimes(1);
      });
    });

    describe('while the rate-limit store is not ready', () => {
      const client: any = ratelimitRedis.client;
      let ready: boolean;

      beforeEach(() => {
        config.RATE_LIMIT_ENABLED = true;
        ready = client.ready;
        client.ready = false;
      });

      afterEach(() => {
        client.ready = ready;
        config.RATE_LIMIT_ENABLED = false;
      });

      it('signs in an existing user but refuses a new sub-org', async () => {
        jest.mocked(mockParentApiClient.createSubOrganization).mockClear();
        jest.mocked(mockParentApiClient.emailAuth).mockResolvedValue({
          activity: { result: { emailAuthResult: { apiKeyId: 'api-key-id', userId: 'user-id' } } },
        } as any);

        const response = await controller.signIn({
          signinMethod: SigninMethod.EMAIL,
          userEmail: 'test@gmail.com',
          targetPublicKey: 'target-public-key',
        });
        expect(response.apiKeyId).toEqual('api-key-id');

        await expect(controller.signIn({
          signinMethod: SigninMethod.EMAIL,
          userEmail: 'new-user-store-down@gmail.com',
          targetPublicKey: 'target-public-key',
        })).rejects.toThrow(TurnkeyError);
        expect(jest.mocked(mockParentApiClient.createSubOrganization)).not.toHaveBeenCalled();
      });

      it.each(['/signin', '/otp/init', '/uploadAddress'])(
        '%s fails open instead of refusing',
        async (path: string) => {
          // As the client answers while it is not ready: it fails at once, nothing is queued.
          const consumes = [defaultRateLimiter, turnkeyIpRateLimiter].map(
            (limiter) => jest.spyOn(limiter, 'consume').mockRejectedValue(new Error('not ready')),
          );
          try {
            // An empty body stops at validation, after the limiters.
            await request(express().use(express.json()).use(turnkeyRouter))
              .post(path)
              .set('cf-connecting-ip', '203.0.113.30')
              .send({})
              .expect(400);
            consumes.forEach((consume) => expect(consume).toHaveBeenCalledTimes(1));
          } finally {
            consumes.forEach((consume) => consume.mockRestore());
          }
        },
      );

      it.each(['/otp/verify', '/otp/login'])(
        '%s fails open instead of refusing',
        async (path: string) => {
          const consumes = [defaultRateLimiter, turnkeyOtpVerifyRateLimiter].map(
            (limiter) => jest.spyOn(limiter, 'consume').mockRejectedValue(new Error('not ready')),
          );
          try {
            await request(express().use(express.json()).use(turnkeyRouter))
              .post(path)
              .set('cf-connecting-ip', '203.0.113.30')
              .send({})
              .expect(400);
            consumes.forEach((consume) => expect(consume).toHaveBeenCalledTimes(1));
          } finally {
            consumes.forEach((consume) => consume.mockRestore());
          }
        },
      );
    });

    describe('Social signin', () => {
      it('should successfully sign in existing user with social', async () => {
        jest.mocked(mockParentApiClient.getSubOrgIds).mockResolvedValueOnce({
          organizationIds: ['test-suborg-id'],
        } as any);
        jest.mocked(mockParentApiClient.oauthLogin).mockResolvedValue({
          activity: {
            result: {
              oauthLoginResult: {
                session: 'session-token',
              },
            },
          },
        } as any);
        const response = await controller.signIn({
          signinMethod: SigninMethod.SOCIAL,
          targetPublicKey: 'target-public-key',
          provider: 'google',
          oidcToken: 'oidc-token',
        });

        expect(response?.session).toEqual('session-token');
      });

      it('should return the dydx address if it exists', async () => {
        jest.mocked(mockParentApiClient.getSubOrgIds).mockResolvedValueOnce({
          organizationIds: ['test-suborg-id'],
        } as any);
        jest.mocked(mockParentApiClient.oauthLogin).mockResolvedValue({
          activity: {
            result: {
              oauthLoginResult: {
                session: 'session-token',
              },
            },
          },
        } as any);
        const response = await controller.signIn({
          signinMethod: SigninMethod.SOCIAL,
          targetPublicKey: 'target-public-key',
          provider: 'google',
          oidcToken: 'oidc-token',
        });

        expect(response?.dydxAddress).toEqual('dydx1234567890123456789012345678901234567890');
      });

      it('should throw error when required fields are missing', async () => {
        await expect(controller.signIn({
          signinMethod: SigninMethod.SOCIAL,
          targetPublicKey: 'target-public-key',
          provider: 'google',
        })).rejects.toThrow();
      });
    });

    describe('Passkey signin', () => {
      const mockAttestation = {
        credentialId: 'credential-id',
        clientDataJson: 'client-data',
        attestationObject: 'attestation-object',
        transports: ['AUTHENTICATOR_TRANSPORT_USB'],
      };

      it('should create new user', async () => {
        jest.mocked(mockParentApiClient.createSubOrganization).mockResolvedValueOnce({
          subOrganizationId: 'test-suborg-id-2',
          rootUserIds: ['user-id', 'user-id-2'],
          wallet: {
            addresses: ['0x1232', 'svm-address2'],
          },
        } as any);
        jest.mocked(mockParentApiClient.getSubOrgIds).mockResolvedValueOnce({
          organizationIds: ['test-suborg-id-2'],
        } as any);
        jest.mocked(mockBridgeSenderApiClient.getUser).mockResolvedValue({
          user: { userId: 'user-id-2', authenticators: [{ credentialId: 'credential-id' }] },
        } as any);

        const response = await controller.signIn({
          signinMethod: SigninMethod.PASSKEY,
          challenge: 'challenge',
          attestation: mockAttestation as any,
        });

        expect(response?.organizationId).toEqual('test-suborg-id-2');
        expect(response?.salt).toBeDefined();
      });

      it('should successfully sign in existing user with passkey', async () => {
        jest.mocked(mockParentApiClient.getSubOrgIds).mockResolvedValueOnce({
          organizationIds: ['test-suborg-id'],
        } as any);

        const response = await controller.signIn({
          signinMethod: SigninMethod.PASSKEY,
          challenge: 'challenge',
          attestation: mockAttestation as any,
        });

        expect(response?.organizationId).toEqual('test-suborg-id');
      });

      it('should throw error when required fields are missing', async () => {
        await expect(controller.signIn({
          signinMethod: SigninMethod.PASSKEY,
          challenge: 'challenge',
          attestation: undefined,
        })).rejects.toThrow();
      });

      it('should return the dydx address if it exists', async () => {
        jest.mocked(mockParentApiClient.getSubOrgIds).mockResolvedValueOnce({
          organizationIds: ['test-suborg-id'],
        } as any);
        // await TurnkeyUsersTable.create(mockUser);

        const response = await controller.signIn({
          signinMethod: SigninMethod.PASSKEY,
          challenge: 'challenge',
          attestation: mockAttestation as any,
        });

        expect(response?.dydxAddress).toEqual('dydx1234567890123456789012345678901234567890');
      });
    });
  });

  describe('POST /uploadDydxAddress', () => {
    it('should upload the dydx address', async () => {
      const newDydxAddress = 'dydx1234567890123456789012345678901234567891';
      const signature = await generatedEvmWallet.signMessage({ message: newDydxAddress });
      jest.mocked(mockBridgeSenderApiClient.getUsers).mockResolvedValue({
        users: [
          { userId: 'user-id-2', userName: 'API User' },
        ],
      } as any);
      const response = await controller.uploadAddress({
        dydxAddress: newDydxAddress,
        signature,
      });

      expect(response).toEqual({ success: true });

      // verify the dydx address is updated in the database
      const user = await TurnkeyUsersTable.findByEmail('test3@example.com');
      expect(user?.dydx_address).toEqual('dydx1234567890123456789012345678901234567891');

      // verify that PolicyEngine methods were called
      expect(mockPolicyEngine.configurePolicy).toHaveBeenCalledWith(
        user?.suborg_id,
        user?.evm_address,
      );
      // The user has not yet named the Injective account their deposits go to.
      expect(user?.injective_address).toBeNull();
      expect(mockPolicyEngine.removeSelfFromRootQuorum).toHaveBeenCalledWith(
        user?.suborg_id,
      );
    });
  });

  describe('Encrypted Email OTP endpoints', () => {
    const verificationPublicKey = '02abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890';
    const sessionPublicKey = '031234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef';

    const createMockVerificationToken = (overrides: Record<string, unknown> = {}): string => {
      const header = Buffer.from(JSON.stringify({ alg: 'ES256', typ: 'JWT' })).toString(
        'base64url',
      );
      const payload = Buffer.from(
        JSON.stringify({
          id: 'otp-token-id-1',
          verification_type: 'OTP_TYPE_EMAIL',
          contact: 'test@gmail.com',
          organization_id: config.TURNKEY_ORGANIZATION_ID || 'parent-org-id',
          public_key: verificationPublicKey,
          exp: String(Date.now() + 300_000),
          ...overrides,
        }),
      ).toString('base64url');
      return `${header}.${payload}.mock-sig`;
    };

    const makeClientSignature = (
      pubKey: string = verificationPublicKey,
      message: string = '{"type":"USAGE_TYPE_LOGIN"}',
    ): TurnkeyClientSignature => ({
      scheme: 'CLIENT_SIGNATURE_SCHEME_API_P256',
      publicKey: pubKey,
      message,
      signature: '3045022100abcdef',
    });

    beforeEach(() => {
      jest.mocked(mockParentApiClient.initOtp).mockReset();
      jest.mocked(mockParentApiClient.verifyOtp).mockReset();
      jest.mocked(mockParentApiClient.otpLogin).mockReset();
      jest.mocked(mockParentApiClient.createSubOrganization).mockReset();
    });

    describe('POST /otp/init', () => {
      it('initiates email OTP on parent org with top-level appName without creating a sub-org', async () => {
        jest.mocked(mockParentApiClient.initOtp).mockResolvedValueOnce({
          otpId: 'otp-id-123',
          otpEncryptionTargetBundle: 'enclave-target-bundle',
        } as any);

        const response = await controller.initOtp(
          { userEmail: '  Test@Gmail.com  ' },
          '203.0.113.42',
        );

        expect(response).toEqual({
          otpId: 'otp-id-123',
          otpEncryptionTargetBundle: 'enclave-target-bundle',
        });
        expect(mockParentApiClient.createSubOrganization).not.toHaveBeenCalled();
        expect(mockParentApiClient.initOtp).toHaveBeenCalledWith({
          organizationId: config.TURNKEY_ORGANIZATION_ID,
          otpType: 'OTP_TYPE_EMAIL',
          contact: 'test@gmail.com',
          appName: TURNKEY_EMAIL_CUSTOMIZATION.APP_NAME,
          sendFromEmailAddress: config.TURNKEY_EMAIL_SENDER_ADDRESS,
          sendFromEmailSenderName: config.TURNKEY_EMAIL_SENDER_NAME,
          emailCustomization: {
            logoUrl: TURNKEY_EMAIL_CUSTOMIZATION.LOGO_URL,
          },
          otpLength: config.TURNKEY_OTP_LENGTH ?? 6,
          alphanumeric: config.TURNKEY_OTP_ALPHANUMERIC ?? false,
          userIdentifier: createHash('sha256').update('203.0.113.42').digest('hex'),
        });
      });

      it('passes templateId in emailCustomization when TURNKEY_OTP_EMAIL_TEMPLATE_ID is set', async () => {
        const prevTemplateId = config.TURNKEY_OTP_EMAIL_TEMPLATE_ID;
        config.TURNKEY_OTP_EMAIL_TEMPLATE_ID = 'tmpl-otp-1';
        try {
          jest.mocked(mockParentApiClient.initOtp).mockResolvedValueOnce({
            activity: {
              result: {
                initOtpResultV2: {
                  otpId: 'otp-id-nested',
                  otpEncryptionTargetBundle: 'bundle-nested',
                },
              },
            },
          } as any);

          const response = await controller.initOtp({ userEmail: 'new@gmail.com' });
          expect(response).toEqual({
            otpId: 'otp-id-nested',
            otpEncryptionTargetBundle: 'bundle-nested',
          });
          expect(mockParentApiClient.initOtp).toHaveBeenCalledWith(
            expect.objectContaining({
              emailCustomization: {
                logoUrl: TURNKEY_EMAIL_CUSTOMIZATION.LOGO_URL,
                templateId: 'tmpl-otp-1',
              },
            }),
          );
        } finally {
          config.TURNKEY_OTP_EMAIL_TEMPLATE_ID = prevTemplateId;
        }
      });

      it('rejects invalid email addresses with TurnkeyError', async () => {
        await expect(controller.initOtp({ userEmail: 'not-an-email' })).rejects.toThrow(
          TurnkeyError,
        );
        expect(mockParentApiClient.initOtp).not.toHaveBeenCalled();
      });

      it.each([
        ['a reserved test domain', 'otp-new-user@example.com'],
        ['a blocked domain', 'otp-new-user@euploading.com'],
        ['a disposable domain', 'otp-new-user@mailinator.com'],
      ])('refuses a sign-up from %s without requesting an OTP', async (
        _name: string,
        userEmail: string,
      ) => {
        await expect(controller.initOtp({ userEmail })).rejects.toThrow(EMAIL_REFUSED_MESSAGE);

        expect(mockParentApiClient.initOtp).not.toHaveBeenCalled();
        expect(mockParentApiClient.createSubOrganization).not.toHaveBeenCalled();
      });

      it('requests no OTP for an existing user on a blocked domain', async () => {
        await TurnkeyUsersTable.create({
          ...mockUser,
          suborg_id: 'otp-blocked-domain-suborg-id',
          email: 'otp-existing-user@euploading.com',
          evm_address: '0x4234567890123456789012345678901234567890',
          svm_address: 'svm4234567890123456789012345678901234567890',
          dydx_address: undefined,
        });

        await expect(
          controller.initOtp({ userEmail: 'otp-existing-user@euploading.com' }),
        ).rejects.toThrow(EMAIL_REFUSED_MESSAGE);

        expect(mockParentApiClient.initOtp).not.toHaveBeenCalled();
      });

      it('still requests an OTP for an existing user on a disposable domain', async () => {
        await TurnkeyUsersTable.create({
          ...mockUser,
          suborg_id: 'otp-disposable-domain-suborg-id',
          email: 'otp-existing-user@mailinator.com',
          evm_address: '0x5234567890123456789012345678901234567890',
          svm_address: 'svm5234567890123456789012345678901234567890',
          dydx_address: undefined,
        });
        jest.mocked(mockParentApiClient.initOtp).mockResolvedValueOnce({
          otpId: 'otp-id-disposable',
          otpEncryptionTargetBundle: 'enclave-target-bundle',
        } as any);

        const response = await controller.initOtp({
          userEmail: 'otp-existing-user@mailinator.com',
        });

        expect(response.otpId).toEqual('otp-id-disposable');
        expect(mockParentApiClient.initOtp).toHaveBeenCalledTimes(1);
      });

      it('refuses a sign-up from an alias without requesting an OTP', async () => {
        await expect(
          controller.initOtp({ userEmail: 'Otp-New-User+Alias@gmail.com' }),
        ).rejects.toThrow(PLUS_ALIAS_REFUSED_MESSAGE);

        expect(mockParentApiClient.initOtp).not.toHaveBeenCalled();
        expect(mockParentApiClient.createSubOrganization).not.toHaveBeenCalled();
      });

      it('still requests an OTP for an existing user who signed up with an alias', async () => {
        await TurnkeyUsersTable.create({
          ...mockUser,
          suborg_id: 'otp-alias-suborg-id',
          email: 'otp-existing-user+alias@gmail.com',
          evm_address: '0x7234567890123456789012345678901234567890',
          svm_address: 'svm7234567890123456789012345678901234567890',
          dydx_address: undefined,
        });
        jest.mocked(mockParentApiClient.initOtp).mockResolvedValueOnce({
          otpId: 'otp-id-alias',
          otpEncryptionTargetBundle: 'enclave-target-bundle',
        } as any);

        const response = await controller.initOtp({
          userEmail: 'Otp-Existing-User+Alias@gmail.com',
        });

        expect(response.otpId).toEqual('otp-id-alias');
        expect(mockParentApiClient.initOtp).toHaveBeenCalledWith(
          expect.objectContaining({ contact: 'otp-existing-user+alias@gmail.com' }),
        );
      });
    });

    describe('POST /otp/verify', () => {
      it('verifies encrypted bundle and reports userExists=true for existing user', async () => {
        const token = createMockVerificationToken({ contact: 'TEST@gmail.com' });
        jest.mocked(mockParentApiClient.verifyOtp).mockResolvedValueOnce({
          verificationToken: token,
        } as any);

        const response = await controller.verifyOtp({
          otpId: 'otp-id-123',
          encryptedOtpBundle: 'hpke-encrypted-bundle',
        });

        expect(mockParentApiClient.verifyOtp).toHaveBeenCalledWith({
          organizationId: config.TURNKEY_ORGANIZATION_ID,
          otpId: 'otp-id-123',
          encryptedOtpBundle: 'hpke-encrypted-bundle',
        });
        expect(response).toEqual({
          verificationToken: token,
          userExists: true,
          email: 'test@gmail.com',
        });
      });

      it('reports userExists=false for an unknown verified email without creating a sub-org', async () => {
        const token = createMockVerificationToken({ contact: 'unregistered@example.com' });
        jest.mocked(mockParentApiClient.verifyOtp).mockResolvedValueOnce({
          verificationToken: token,
        } as any);

        const response = await controller.verifyOtp({
          otpId: 'otp-id-456',
          encryptedOtpBundle: 'hpke-encrypted-bundle-2',
        });

        expect(mockParentApiClient.createSubOrganization).not.toHaveBeenCalled();
        expect(response).toEqual({
          verificationToken: token,
          userExists: false,
          email: 'unregistered@example.com',
        });
      });
    });

    describe('POST /otp/login', () => {
      it('logs in an existing user with OTP_LOGIN_V2 and returns session + salt + dydxAddress', async () => {
        const token = createMockVerificationToken({ contact: 'test@gmail.com' });
        const loginSignature = makeClientSignature();
        jest.mocked(mockParentApiClient.otpLogin).mockResolvedValueOnce({
          session: 'session-jwt-existing',
        } as any);

        const response = await controller.otpLogin({
          verificationToken: token,
          publicKey: sessionPublicKey,
          clientSignature: loginSignature,
        });

        expect(mockParentApiClient.createSubOrganization).not.toHaveBeenCalled();
        expect(mockParentApiClient.otpLogin).toHaveBeenCalledWith({
          organizationId: 'test-suborg-id',
          verificationToken: token,
          publicKey: sessionPublicKey,
          clientSignature: loginSignature,
          invalidateExisting: true,
        });
        expect(response).toEqual({
          session: 'session-jwt-existing',
          organizationId: 'test-suborg-id',
          salt: 'test-salt',
          dydxAddress: 'dydx1234567890123456789012345678901234567890',
        });
      });

      it('creates sub-org (V8) with verificationToken + signupClientSignature and logs in new user', async () => {
        const token = createMockVerificationToken({ contact: 'otp-new-user@example.com' });
        const signupSignature = makeClientSignature(
          verificationPublicKey,
          '{"type":"USAGE_TYPE_SIGNUP"}',
        );
        const loginSignature = makeClientSignature();

        jest.mocked(mockParentApiClient.createSubOrganization).mockResolvedValueOnce({
          subOrganizationId: 'otp-suborg-new',
          rootUserIds: ['end-user-id', 'api-user-id'],
          wallet: {
            addresses: [
              '0x1111111111111111111111111111111111111111',
              'svmNewOtpAddress111111111111111111111111111',
            ],
          },
        } as any);
        jest.mocked(mockParentApiClient.otpLogin).mockResolvedValueOnce({
          session: 'session-jwt-new',
        } as any);

        const response = await controller.otpLogin({
          verificationToken: token,
          publicKey: sessionPublicKey,
          clientSignature: loginSignature,
          signupClientSignature: signupSignature,
        });

        expect(mockParentApiClient.createSubOrganization).toHaveBeenCalledWith(
          expect.objectContaining({
            verificationToken: token,
            clientSignature: signupSignature,
            rootUsers: expect.arrayContaining([
              expect.objectContaining({
                userName: 'End User',
                userEmail: 'otp-new-user@example.com',
              }),
            ]),
          }),
        );
        expect(mockParentApiClient.otpLogin).toHaveBeenCalledWith({
          organizationId: 'otp-suborg-new',
          verificationToken: token,
          publicKey: sessionPublicKey,
          clientSignature: loginSignature,
          invalidateExisting: true,
        });

        const storedUser = await TurnkeyUsersTable.findByEmail('otp-new-user@example.com');
        expect(storedUser).toBeDefined();
        expect(storedUser?.suborg_id).toEqual('otp-suborg-new');
        expect(response).toEqual({
          session: 'session-jwt-new',
          organizationId: 'otp-suborg-new',
          salt: storedUser?.salt,
          dydxAddress: '',
        });
      });

      it('rejects new user OTP login without signupClientSignature before reserving a sub-org slot', async () => {
        const token = createMockVerificationToken({ contact: 'missing-signup-sig@example.com' });
        const consume = jest.spyOn(turnkeyNewSuborgGlobalLimiter, 'consume');
        try {
          await expect(
            controller.otpLogin({
              verificationToken: token,
              publicKey: sessionPublicKey,
              clientSignature: makeClientSignature(),
            }),
          ).rejects.toThrow(TurnkeyError);
          expect(consume).not.toHaveBeenCalled();
          expect(mockParentApiClient.createSubOrganization).not.toHaveBeenCalled();
        } finally {
          consume.mockRestore();
        }
      });

      it('rejects when clientSignature or signupClientSignature publicKey mismatches verificationToken', async () => {
        const token = createMockVerificationToken({ contact: 'mismatch-user@example.com' });
        const wrongKeySig = makeClientSignature('02deadbeef');

        await expect(
          controller.otpLogin({
            verificationToken: token,
            publicKey: sessionPublicKey,
            clientSignature: wrongKeySig,
          }),
        ).rejects.toThrow('Client signature public key does not match verification token');

        await expect(
          controller.otpLogin({
            verificationToken: token,
            publicKey: sessionPublicKey,
            clientSignature: makeClientSignature(),
            signupClientSignature: wrongKeySig,
          }),
        ).rejects.toThrow('Signup client signature public key does not match verification token');
      });

      it('signs in an existing OTP user while Redis is down, but refuses a new sub-org', async () => {
        const redisClient: any = ratelimitRedis.client;
        const prevReady = redisClient.ready;
        config.RATE_LIMIT_ENABLED = true;
        redisClient.ready = false;
        try {
          const existingToken = createMockVerificationToken({ contact: 'test@gmail.com' });
          jest.mocked(mockParentApiClient.otpLogin).mockResolvedValueOnce({
            session: 'session-during-outage',
          } as any);

          const loginResp = await controller.otpLogin({
            verificationToken: existingToken,
            publicKey: sessionPublicKey,
            clientSignature: makeClientSignature(),
          });
          expect(loginResp.session).toEqual('session-during-outage');

          const newUserToken = createMockVerificationToken({
            contact: 'blocked-during-outage@example.com',
          });
          await expect(
            controller.otpLogin({
              verificationToken: newUserToken,
              publicKey: sessionPublicKey,
              clientSignature: makeClientSignature(),
              signupClientSignature: makeClientSignature(),
            }),
          ).rejects.toThrow(TurnkeyError);
          expect(mockParentApiClient.createSubOrganization).not.toHaveBeenCalled();
        } finally {
          redisClient.ready = prevReady;
          config.RATE_LIMIT_ENABLED = false;
        }
      });

      it('strips unvalidated extra properties from clientSignature on POST /otp/login route', async () => {
        const token = createMockVerificationToken({ contact: 'test@gmail.com' });
        const otpLoginSpy = jest
          .spyOn(TurnkeyController.prototype, 'otpLogin')
          .mockResolvedValueOnce({
            session: 'route-session',
            organizationId: 'test-suborg-id',
            salt: 'test-salt',
            dydxAddress: '',
          });

        try {
          const res = await request(express().use(express.json()).use(turnkeyRouter))
            .post('/otp/login')
            .send({
              verificationToken: token,
              publicKey: sessionPublicKey,
              extraTopLevelField: 'ignored',
              clientSignature: {
                ...makeClientSignature(),
                injectedField: 'should-be-stripped',
              },
            })
            .expect(200);

          expect(res.body.session).toEqual('route-session');
          expect(otpLoginSpy).toHaveBeenCalledWith(
            {
              verificationToken: token,
              publicKey: sessionPublicKey,
              clientSignature: makeClientSignature(),
            },
            undefined,
          );
        } finally {
          otpLoginSpy.mockRestore();
        }
      });
    });
  });

  describe('Turnstile check', () => {
    const emailSignin = {
      signinMethod: SigninMethod.EMAIL,
      userEmail: 'turnstile-user@gmail.com',
      targetPublicKey: 'target-public-key',
    };
    const otpInit = { userEmail: 'turnstile-user@gmail.com' };
    // Each route that sends an email, with a valid request that has no token.
    const emailRoutes: [string, object][] = [
      ['/signin', emailSignin],
      ['/otp/init', otpInit],
    ];

    const storeClient: any = ratelimitRedis.client;
    let storeReady: boolean;
    let siteverify: jest.SpyInstance;
    // Records a token as used. No token was used before, unless a test says so.
    let recordToken: jest.SpyInstance;
    // The controller methods that send the email. A request reaches them only past the check.
    let sendEmail: Record<string, jest.SpyInstance>;

    const post = (path: string, body: object): request.Test => (
      request(express().use(express.json()).use(turnkeyRouter)).post(path).send(body)
    );
    const siteverifyAnswers = (body: object): void => {
      siteverify.mockResolvedValue({ ok: true, status: 200, json: () => Promise.resolve(body) });
    };

    beforeEach(() => {
      config.TURNSTILE_SECRET_KEY = 'test-secret-key';
      config.TURNSTILE_ENFORCED = true;
      siteverify = jest.spyOn(nodeFetch, 'default')
        .mockRejectedValue(new Error('unexpected request'));
      storeReady = storeClient.ready;
      storeClient.ready = true;
      recordToken = jest.spyOn(turnstileTokenLimiter, 'consume').mockResolvedValue({} as any);
      sendEmail = {
        '/signin': jest.spyOn(TurnkeyController.prototype, 'signIn')
          .mockResolvedValue({ salt: 'salt' }),
        '/otp/init': jest.spyOn(TurnkeyController.prototype, 'initOtp')
          .mockResolvedValue({ otpId: 'otp-id', otpEncryptionTargetBundle: 'bundle' }),
      };
    });

    afterEach(() => {
      [siteverify, recordToken, ...Object.values(sendEmail)].forEach((spy) => spy.mockRestore());
      storeClient.ready = storeReady;
      config.TURNSTILE_SECRET_KEY = '';
      config.TURNSTILE_ENFORCED = false;
    });

    it.each(emailRoutes)('%s sends no email for a request without a token', async (
      path: string,
      body: object,
    ) => {
      const response = await post(path, body).expect(400);

      expect(response.body.errors).toEqual([
        { type: 'TURNSTILE_ERROR', msg: 'turnstileToken is required' },
      ]);
      expect(sendEmail[path]).not.toHaveBeenCalled();
      expect(siteverify).not.toHaveBeenCalled();
    });

    it.each(emailRoutes)('%s sends no email for a token Cloudflare refuses', async (
      path: string,
      body: object,
    ) => {
      siteverifyAnswers({ success: false, 'error-codes': ['invalid-input-response'] });

      const response = await post(path, { ...body, turnstileToken: 'made-up' }).expect(400);

      expect(response.body.errors[0].type).toEqual('TURNSTILE_ERROR');
      expect(sendEmail[path]).not.toHaveBeenCalled();
    });

    it.each(emailRoutes)('%s sends the email for a valid token', async (
      path: string,
      body: object,
    ) => {
      siteverifyAnswers({ success: true, hostname: 'dydx.trade' });

      await post(path, { ...body, turnstileToken: 'solved' }).expect(200);

      expect(sendEmail[path]).toHaveBeenCalledTimes(1);
      expect(siteverify).toHaveBeenCalledTimes(1);
      expect(new URLSearchParams(siteverify.mock.calls[0][1].body).get('response'))
        .toEqual('solved');
    });

    it.each(emailRoutes)('%s sends no email for a token that was used before', async (
      path: string,
      body: object,
    ) => {
      // As the limiter refuses: with its result, which is not an Error.
      recordToken.mockRejectedValue({ remainingPoints: 0, msBeforeNext: 120_000 });
      siteverifyAnswers({ success: true, hostname: 'dydx.trade' });

      const response = await post(path, { ...body, turnstileToken: 'solved' }).expect(400);

      expect(response.body.errors[0].type).toEqual('TURNSTILE_ERROR');
      expect(sendEmail[path]).not.toHaveBeenCalled();
      expect(siteverify).not.toHaveBeenCalled();
    });

    it.each(emailRoutes)('%s sends no email for a token solved on another site', async (
      path: string,
      body: object,
    ) => {
      siteverifyAnswers({ success: true, hostname: 'example.com' });

      const response = await post(path, { ...body, turnstileToken: 'solved' }).expect(400);

      expect(response.body.errors[0].type).toEqual('TURNSTILE_ERROR');
      expect(sendEmail[path]).not.toHaveBeenCalled();
    });

    it.each(emailRoutes)('%s sends no email for a token Cloudflare cannot parse', async (
      path: string,
      body: object,
    ) => {
      siteverifyAnswers({ success: false, 'error-codes': ['bad-request'] });

      await post(path, { ...body, turnstileToken: 'solved' }).expect(400);
      // Not of the characters of a token: refused before Cloudflare is asked.
      await post(path, { ...body, turnstileToken: '\u4e2d'.repeat(2048) }).expect(400);

      expect(sendEmail[path]).not.toHaveBeenCalled();
      expect(siteverify).toHaveBeenCalledTimes(1);
    });

    it.each(emailRoutes)('%s sends the email when the token cannot be checked', async (
      path: string,
      body: object,
    ) => {
      siteverify.mockRejectedValue(new Error('network timeout'));

      await post(path, { ...body, turnstileToken: 'solved' }).expect(200);

      expect(sendEmail[path]).toHaveBeenCalledTimes(1);
    });

    it.each(emailRoutes)('%s does not use up the token of a request that fails validation', async (
      path: string,
      body: object,
    ) => {
      await post(path, { ...body, userEmail: 'not-an-email', turnstileToken: 'solved' })
        .expect(400);

      expect(recordToken).not.toHaveBeenCalled();
      expect(siteverify).not.toHaveBeenCalled();
      expect(sendEmail[path]).not.toHaveBeenCalled();
    });

    it.each([
      ['with a valid token', { turnstileToken: 'solved' }],
      ['without a token', {}],
    ])('/signin refuses a sign-in method given as a list, %s', async (
      _name: string,
      token: object,
    ) => {
      siteverifyAnswers({ success: true, hostname: 'dydx.trade' });

      const response = await post('/signin', {
        ...emailSignin,
        ...token,
        signinMethod: [SigninMethod.EMAIL],
      }).expect(400);

      expect(response.body.errors).toEqual([expect.objectContaining({
        param: 'signinMethod',
        msg: 'Must be one of: social, passkey, email',
      })]);
      expect(sendEmail['/signin']).not.toHaveBeenCalled();
      expect(siteverify).not.toHaveBeenCalled();
    });

    it.each([
      ['social', {
        signinMethod: SigninMethod.SOCIAL,
        provider: 'google',
        oidcToken: 'oidc-token',
        targetPublicKey: 'target-public-key',
      }],
      ['passkey', {
        signinMethod: SigninMethod.PASSKEY,
        challenge: 'challenge',
        attestation: { credentialId: 'credential-id' },
      }],
    ])('/signin asks no token of a %s sign-in, which sends no email', async (
      _name: string,
      body: object,
    ) => {
      await post('/signin', body).expect(200);

      expect(sendEmail['/signin']).toHaveBeenCalledTimes(1);
      expect(siteverify).not.toHaveBeenCalled();
    });

    it.each(emailRoutes)('%s sends the email without a token while not enforced', async (
      path: string,
      body: object,
    ) => {
      config.TURNSTILE_ENFORCED = false;

      await post(path, body).expect(200);

      expect(sendEmail[path]).toHaveBeenCalledTimes(1);
    });
  });

  describe('Legacy email sign-in switch', () => {
    const emailSignin = {
      signinMethod: SigninMethod.EMAIL,
      userEmail: 'legacy-user@gmail.com',
      targetPublicKey: 'target-public-key',
    };
    const otherSignins: [string, object][] = [
      [SigninMethod.SOCIAL, {
        signinMethod: SigninMethod.SOCIAL,
        provider: 'google',
        oidcToken: 'oidc-token',
        targetPublicKey: 'target-public-key',
      }],
      [SigninMethod.PASSKEY, {
        signinMethod: SigninMethod.PASSKEY,
        challenge: 'challenge',
        attestation: { credentialId: 'credential-id' },
      }],
    ];

    let signIn: jest.SpyInstance;
    let increment: jest.SpyInstance;

    const post = (body: object): request.Test => (
      request(express().use(express.json()).use(turnkeyRouter)).post('/signin').send(body)
    );
    // The tags of each count of a /signin request.
    const counted = (): object[] => increment.mock.calls
      .filter(([name]: [string]) => name === `${config.SERVICE_NAME}.turnkey_signin`)
      .map(([, , tags]: [string, number, object]) => tags);

    beforeEach(() => {
      signIn = jest.spyOn(TurnkeyController.prototype, 'signIn').mockResolvedValue({ salt: 'salt' });
      increment = jest.spyOn(stats, 'increment');
    });

    afterEach(() => {
      signIn.mockRestore();
      increment.mockRestore();
      config.TURNKEY_LEGACY_EMAIL_SIGNIN_ENABLED = true;
    });

    it('is off unless it is switched on', () => {
      // The config this file runs with sets it, so that the tests of the legacy sign-in reach it.
      const { default: actualConfig } = jest.requireActual('../../../../src/config');

      expect(actualConfig.TURNKEY_LEGACY_EMAIL_SIGNIN_ENABLED).toBe(false);
    });

    it('signs in by email while the legacy sign-in is on, and counts it', async () => {
      await post(emailSignin).expect(200);

      expect(signIn).toHaveBeenCalledTimes(1);
      expect(counted()).toEqual([{ signin_method: 'email', retired: 'false' }]);
    });

    it('refuses an email sign-in once the legacy sign-in is off, and counts it', async () => {
      config.TURNKEY_LEGACY_EMAIL_SIGNIN_ENABLED = false;

      const response = await post(emailSignin).expect(400);

      expect(response.body.errors).toEqual([{
        type: 'EMAIL_SIGNIN_RETIRED',
        msg: expect.stringContaining('no longer available'),
      }]);
      expect(signIn).not.toHaveBeenCalled();
      expect(counted()).toEqual([{ signin_method: 'email', retired: 'true' }]);
    });

    it('does not use up the Turnstile token of an email sign-in it refuses', async () => {
      config.TURNKEY_LEGACY_EMAIL_SIGNIN_ENABLED = false;
      config.TURNSTILE_SECRET_KEY = 'test-secret-key';
      config.TURNSTILE_ENFORCED = true;
      const siteverify = jest.spyOn(nodeFetch, 'default')
        .mockRejectedValue(new Error('unexpected request'));
      const recordToken = jest.spyOn(turnstileTokenLimiter, 'consume');

      try {
        const response = await post({ ...emailSignin, turnstileToken: 'solved' }).expect(400);

        expect(response.body.errors[0].type).toEqual('EMAIL_SIGNIN_RETIRED');
        expect(recordToken).not.toHaveBeenCalled();
        expect(siteverify).not.toHaveBeenCalled();
      } finally {
        siteverify.mockRestore();
        recordToken.mockRestore();
        config.TURNSTILE_SECRET_KEY = '';
        config.TURNSTILE_ENFORCED = false;
      }
    });

    it.each(otherSignins)('still signs in by %s once the legacy sign-in is off', async (
      method: string,
      body: object,
    ) => {
      config.TURNKEY_LEGACY_EMAIL_SIGNIN_ENABLED = false;

      await post(body).expect(200);

      expect(signIn).toHaveBeenCalledTimes(1);
      expect(counted()).toEqual([{ signin_method: method, retired: 'false' }]);
    });

    it('does not count a request that fails validation', async () => {
      await post({ ...emailSignin, signinMethod: 'carrier-pigeon' }).expect(400);
      await post({ ...emailSignin, userEmail: 'not-an-email' }).expect(400);

      expect(counted()).toEqual([]);
    });
  });
});

describe('parseOtpVerificationToken', () => {
  const makeJwt = (payload: Record<string, unknown>): string => {
    const header = Buffer.from(JSON.stringify({ alg: 'ES256', typ: 'JWT' })).toString('base64url');
    const body = Buffer.from(JSON.stringify(payload)).toString('base64url');
    return `${header}.${body}.sig`;
  };

  const baseClaims = () => ({
    id: 'tok-1',
    contact: '  Alice@Example.com ',
    public_key: '02aabbcc',
    organization_id: 'org-123',
    exp: String(Date.now() + 60_000),
  });

  it('parses valid claims with millisecond string exp and normalizes email', () => {
    const parsed = parseOtpVerificationToken(makeJwt(baseClaims()));
    expect(parsed.id).toBe('tok-1');
    expect(parsed.contact).toBe('alice@example.com');
    expect(parsed.publicKey).toBe('02aabbcc');
    expect(parsed.organizationId).toBe('org-123');
  });

  it('supports numeric second-epoch exp claims', () => {
    const expSec = Math.floor(Date.now() / 1_000) + 120;
    const parsed = parseOtpVerificationToken(makeJwt({ ...baseClaims(), exp: expSec }));
    expect(parsed.expMs).toBe(expSec * 1_000);
  });

  it('rejects malformed, expired, non-email, or organization-mismatched tokens', () => {
    expect(() => parseOtpVerificationToken('not-a-jwt')).toThrow(TurnkeyError);
    expect(() => parseOtpVerificationToken(makeJwt({ ...baseClaims(), id: '' }))).toThrow(
      TurnkeyError,
    );
    expect(() => parseOtpVerificationToken(
      makeJwt({ ...baseClaims(), contact: '+15551234567' }),
    )).toThrow(TurnkeyError);
    expect(() => parseOtpVerificationToken(
      makeJwt({ ...baseClaims(), public_key: '' }),
    )).toThrow(TurnkeyError);
    expect(() => parseOtpVerificationToken(
      makeJwt({ ...baseClaims(), exp: String(Date.now() - 1_000) }),
    )).toThrow('OTP verification token has expired');

    const prevOrgId = config.TURNKEY_ORGANIZATION_ID;
    config.TURNKEY_ORGANIZATION_ID = 'expected-parent-org';
    try {
      expect(() => parseOtpVerificationToken(
        makeJwt({ ...baseClaims(), organization_id: 'other-org' }),
      )).toThrow('OTP verification token organization mismatch');
    } finally {
      config.TURNKEY_ORGANIZATION_ID = prevOrgId;
    }
  });
});

describe('isAllowedMagicLink', () => {
  const allowed = 'https://dydx.trade/';

  it.each([
    'https://dydx.trade/?token',
    'https://dydx.trade/portfolio?foo=bar&token',
    'https://dydx.trade/#/trade?token',
  ])('accepts %s', (link) => {
    expect(isAllowedMagicLink(link, allowed)).toBe(true);
  });

  it.each([
    'https://example.com/?token',
    'https://user:pass@dydx.trade/?token',
    'http://dydx.trade/?token',
    'https://dydx.trade:8443/?token',
    'https://dydx.trade?token',
    'https://DYDX.trade/?token',
    'not a url',
  ])('rejects %s', (link) => {
    expect(isAllowedMagicLink(link, allowed)).toBe(false);
  });

  it('enforces a configured path prefix', () => {
    expect(isAllowedMagicLink('https://dydx.trade/app/x?token', 'https://dydx.trade/app/')).toBe(true);
    expect(isAllowedMagicLink('https://dydx.trade/other?token', 'https://dydx.trade/app/')).toBe(false);
  });

  it('rejects everything when the allowed value is not a URL', () => {
    expect(isAllowedMagicLink('https://dydx.trade/?token', '')).toBe(false);
  });
});

describe('extractEmailFromOidcToken', () => {
  // Helper to create a mock JWT token
  const createMockJwtToken = (payload: any): string => {
    const header = { alg: 'RS256', kid: '1670273806824' };
    const signature = 'mock-signature';

    const encodedHeader = Buffer.from(JSON.stringify(header)).toString('base64url');
    const encodedPayload = Buffer.from(JSON.stringify(payload)).toString('base64url');
    const encodedSignature = Buffer.from(signature).toString('base64url');

    return `${encodedHeader}.${encodedPayload}.${encodedSignature}`;
  };

  const mockGooglePayload = {
    iss: 'accounts.google.com',
    aud: 'your-client-id.googleusercontent.com',
    sub: '1234567890',
    email: 'user@example.com',
    email_verified: true,
    name: 'John Doe',
    iat: 1670273806,
    exp: 1670277406,
  };

  const mockApplePayload = {
    iss: 'https://appleid.apple.com',
    aud: 'your-client-id',
    sub: '1234567890',
    email: 'user@privaterelay.appleid.com',
    email_verified: true,
    iat: 1670273806,
    exp: 1670277406,
  };

  it('should extract email from valid Google OIDC token', () => {
    const token = createMockJwtToken(mockGooglePayload);
    const extractedEmail = extractEmailFromOidcToken(token, 'google');

    expect(extractedEmail).toBe('user@example.com');
  });

  it('should extract email from valid Apple OIDC token', () => {
    const token = createMockJwtToken(mockApplePayload);
    const extractedEmail = extractEmailFromOidcToken(token, 'apple');

    expect(extractedEmail).toBe('user@privaterelay.appleid.com');
  });

  it('should handle case insensitive provider names', () => {
    const token = createMockJwtToken(mockGooglePayload);

    const upperCaseResult = extractEmailFromOidcToken(token, 'GOOGLE');
    const mixedCaseResult = extractEmailFromOidcToken(token, 'Google');

    expect(upperCaseResult).toBe('user@example.com');
    expect(mixedCaseResult).toBe('user@example.com');
  });

  it('should return undefined for non-Google/Apple providers', () => {
    const token = createMockJwtToken(mockGooglePayload);
    const extractedEmail = extractEmailFromOidcToken(token, 'facebook');

    expect(extractedEmail).toBeUndefined();
  });

  it('should return undefined when email is missing from payload', () => {
    // eslint-disable-next-line @typescript-eslint/no-unused-vars
    const { email, ...payloadWithoutEmail } = mockGooglePayload;

    const token = createMockJwtToken(payloadWithoutEmail);
    const extractedEmail = extractEmailFromOidcToken(token, 'google');

    expect(extractedEmail).toBeUndefined();
  });

  it('should return undefined when email is not a string', () => {
    const payloadWithInvalidEmail = { ...mockGooglePayload, email: 123 };

    const token = createMockJwtToken(payloadWithInvalidEmail);
    const extractedEmail = extractEmailFromOidcToken(token, 'google');

    expect(extractedEmail).toBeUndefined();
  });

  it('should handle invalid JWT format (not 3 parts)', () => {
    const invalidToken = 'invalid.token';
    const extractedEmail = extractEmailFromOidcToken(invalidToken, 'google');

    expect(extractedEmail).toBeUndefined();
  });

  it('should handle malformed base64 payload', () => {
    const invalidToken = 'header.invalid-base64-payload.signature';
    const extractedEmail = extractEmailFromOidcToken(invalidToken, 'google');

    expect(extractedEmail).toBeUndefined();
  });

  it('should handle invalid JSON in payload', () => {
    const invalidJsonPayload = Buffer.from('invalid-json').toString('base64url');
    const invalidToken = `header.${invalidJsonPayload}.signature`;

    const extractedEmail = extractEmailFromOidcToken(invalidToken, 'google');

    expect(extractedEmail).toBeUndefined();
  });

  it('should handle empty email string', () => {
    const payloadWithEmptyEmail = { ...mockGooglePayload, email: '' };

    const token = createMockJwtToken(payloadWithEmptyEmail);
    const extractedEmail = extractEmailFromOidcToken(token, 'google');

    expect(extractedEmail).toBeUndefined();
  });

  it('should handle null email', () => {
    const payloadWithNullEmail = { ...mockGooglePayload, email: null };

    const token = createMockJwtToken(payloadWithNullEmail);
    const extractedEmail = extractEmailFromOidcToken(token, 'google');

    expect(extractedEmail).toBeUndefined();
  });

  it('should handle real-world Google token structure', () => {
    const realWorldPayload = {
      iss: 'accounts.google.com',
      azp: 'your-client-id.googleusercontent.com',
      aud: 'your-client-id.googleusercontent.com',
      sub: '123456789012345678901',
      email: 'john.doe@gmail.com',
      email_verified: true,
      at_hash: 'abc123def456',
      name: 'John Doe',
      picture: 'https://lh3.googleusercontent.com/a/default-user=s96-c',
      given_name: 'John',
      family_name: 'Doe',
      locale: 'en',
      iat: 1670273806,
      exp: 1670277406,
      jti: 'abc123def456ghi789',
    };

    const token = createMockJwtToken(realWorldPayload);
    const extractedEmail = extractEmailFromOidcToken(token, 'google');

    expect(extractedEmail).toBe('john.doe@gmail.com');
  });

  it('should handle tokens with special characters in email', () => {
    const payloadWithSpecialEmail = {
      ...mockGooglePayload,
      email: 'user+test@example-domain.co.uk',
    };

    const token = createMockJwtToken(payloadWithSpecialEmail);
    const extractedEmail = extractEmailFromOidcToken(token, 'google');

    expect(extractedEmail).toBe('user+test@example-domain.co.uk');
  });

  it('should handle very long email addresses', () => {
    const longEmail = 'very.long.email.address.with.many.dots@very-long-domain-name.example.com';
    const payloadWithLongEmail = {
      ...mockGooglePayload,
      email: longEmail,
    };

    const token = createMockJwtToken(payloadWithLongEmail);
    const extractedEmail = extractEmailFromOidcToken(token, 'google');

    expect(extractedEmail).toBe(longEmail);
  });
});
