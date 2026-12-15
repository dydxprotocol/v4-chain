import {
  dbHelpers,
  testConstants,
  testMocks,
  TransferTable,
  TurnkeyUserCreateObject,
  TurnkeyUsersTable,
} from '@dydxprotocol-indexer/postgres';
import { logger, stats } from '@dydxprotocol-indexer/base';
import { DateTime } from 'luxon';
import { TurnkeyApiClient } from '@turnkey/sdk-server';
import express from 'express';
import request from 'supertest';
import {
  router as turnkeyRouter,
  TurnkeyController,
} from '../../../../src/controllers/api/v4/turnkey-controller';
import { generatePrivateKey, PrivateKeyAccount, privateKeyToAccount } from 'viem/accounts';
import { SigninMethod } from '../../../../src/types';
import { PolicyEngine } from '../../../../src/helpers/policy-engine';
import { extractEmailFromOidcToken } from '../../../../src/lib/turnkey-helpers';
import { isAllowedMagicLink } from '../../../../src/lib/utils';
import { TurnkeyError } from '../../../../src/lib/errors';
import * as alchemyHelpers from '../../../../src/helpers/alchemy-helpers';
import * as emailDeliverability from '../../../../src/lib/email-deliverability';
import { toBech32 } from '@cosmjs/encoding';
import {
  defaultRateLimiter,
  ratelimitRedis,
  turnkeyIpRateLimiter,
  turnkeyNewSuborgGlobalLimiter,
} from '../../../../src/caches/rate-limiters';
import config from '../../../../src/config';

jest.mock('../../../../src/config', () => ({
  ...jest.requireActual('../../../../src/config'),
  MASTER_SIGNER_PUBLIC: '0x1234567890123456789012345678901234567890',
  INDEXER_INTERNAL_IPS: '127.0.0.1',
  TURNKEY_BLOCKED_EMAIL_DOMAINS: 'euploading.com',
  TURNKEY_BLOCK_DISPOSABLE_EMAIL_DOMAINS: true,
  TURNKEY_DISPOSABLE_EMAIL_DOMAIN_EXCEPTIONS: '',
}));

const EMAIL_REFUSED_MESSAGE: string = 'Sign-in emails cannot be sent to this address';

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
    // The config mock leaves keys it does not list undefined.
    config.TURNKEY_SIGNUPS_ENABLED = true;
    await dbHelpers.clearData();
    await dbHelpers.migrate();
    mockParentApiClient = {
      createSubOrganization: jest.fn(),
      emailAuth: jest.fn(),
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

    await TurnkeyUsersTable.create(mockUser);
    await TurnkeyUsersTable.create(mockUser2);
  });

  afterAll(async () => {
    // No cleanup needed for these tests
    await dbHelpers.clearData();
    await dbHelpers.teardown();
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

      it.each(['/signin', '/uploadAddress'])(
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

    describe('for an address used before the sign-up', () => {
      const transferAt: DateTime = DateTime.utc().minus({ days: 1 });
      let addToWebhook: jest.SpyInstance;
      let increment: jest.SpyInstance;
      let warning: jest.SpyInstance;

      // A Turnkey user with a fresh EVM key, as created by sign-up at `createdAt`.
      async function createUser(createdAt: DateTime): Promise<PrivateKeyAccount> {
        const wallet: PrivateKeyAccount = privateKeyToAccount(generatePrivateKey());
        await TurnkeyUsersTable.create({
          suborg_id: `suborg-${wallet.address}`,
          email: `${wallet.address.toLowerCase()}@gmail.com`,
          salt: 'test-salt',
          created_at: createdAt.toISO(),
          evm_address: wallet.address,
          svm_address: `svm-${wallet.address}`,
        });
        return wallet;
      }

      async function upload(
        wallet: PrivateKeyAccount,
        dydxAddress: string,
      ): Promise<{ success: boolean }> {
        return controller.uploadAddress({
          dydxAddress,
          signature: await wallet.signMessage({ message: dydxAddress }),
        });
      }

      beforeAll(async () => {
        await testMocks.seedData();
        await TransferTable.create({
          ...testConstants.defaultTransfer,
          createdAt: transferAt.toISO(),
        });
      });

      beforeEach(() => {
        mockPolicyEngine.configurePolicy.mockClear();
        mockPolicyEngine.removeSelfFromRootQuorum.mockClear();
        // Keeps the accepted upload from calling the real Alchemy API.
        addToWebhook = jest.spyOn(alchemyHelpers, 'addAddressesToAlchemyWebhook').mockResolvedValue();
        increment = jest.spyOn(stats, 'increment');
        warning = jest.spyOn(logger, 'warning');
      });

      afterEach(() => {
        addToWebhook.mockRestore();
        increment.mockRestore();
        warning.mockRestore();
      });

      it('refuses it and changes nothing', async () => {
        const wallet: PrivateKeyAccount = await createUser(DateTime.utc());

        await expect(upload(wallet, testConstants.defaultAddress)).rejects.toThrow(
          new TurnkeyError('This address cannot be linked to this account'),
        );

        expect(mockPolicyEngine.configurePolicy).not.toHaveBeenCalled();
        expect(mockPolicyEngine.removeSelfFromRootQuorum).not.toHaveBeenCalled();
        expect(addToWebhook).not.toHaveBeenCalled();
        const user = await TurnkeyUsersTable.findByEvmAddress(wallet.address);
        expect(user?.dydx_address).toBeNull();
        expect(increment).toHaveBeenCalledWith(
          expect.stringMatching(/\.turnkey_upload_address_rejected$/), 1,
        );
        expect(warning).toHaveBeenCalledWith(expect.objectContaining({
          suborgId: `suborg-${wallet.address}`,
          dydxAddress: testConstants.defaultAddress,
        }));
      });

      it('refuses it through the route with a 400', async () => {
        const wallet: PrivateKeyAccount = await createUser(DateTime.utc());
        const dydxAddress: string = testConstants.defaultAddress;

        const response = await request(express().use(express.json()).use(turnkeyRouter))
          .post('/uploadAddress')
          .send({ dydxAddress, signature: await wallet.signMessage({ message: dydxAddress }) })
          .expect(400);

        expect(response.body.errors[0].msg).toEqual('This address cannot be linked to this account');
        expect(addToWebhook).not.toHaveBeenCalled();
      });

      it('accepts an address whose transfers all come after the sign-up', async () => {
        const wallet: PrivateKeyAccount = await createUser(transferAt.minus({ days: 1 }));

        expect(await upload(wallet, testConstants.defaultAddress)).toEqual({ success: true });

        const user = await TurnkeyUsersTable.findByEvmAddress(wallet.address);
        expect(user?.dydx_address).toEqual(testConstants.defaultAddress);
      });

      describe('with sign-ups switched off', () => {
        beforeEach(() => {
          config.TURNKEY_SIGNUPS_ENABLED = false;
        });

        afterEach(() => {
          config.TURNKEY_SIGNUPS_ENABLED = true;
        });

        it('answers uploadAddress without an error and stores nothing', async () => {
          const wallet: PrivateKeyAccount = await createUser(DateTime.utc());

          expect(await upload(wallet, testConstants.defaultAddress2)).toEqual({ success: false });

          expect(mockPolicyEngine.configurePolicy).not.toHaveBeenCalled();
          expect(mockPolicyEngine.removeSelfFromRootQuorum).not.toHaveBeenCalled();
          expect(addToWebhook).not.toHaveBeenCalled();
          const user = await TurnkeyUsersTable.findByEvmAddress(wallet.address);
          expect(user?.dydx_address).toBeNull();
          expect(increment).toHaveBeenCalledWith(
            expect.stringMatching(/\.turnkey_upload_address_skipped$/), 1,
          );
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

          const assertDeliverable = jest.spyOn(emailDeliverability, 'assertEmailDeliverable');
          try {
            await expect(controller.signIn({
              signinMethod: SigninMethod.EMAIL,
              userEmail: 'new-user-signups-off@gmail.com',
              targetPublicKey: 'target-public-key',
            })).rejects.toThrow('Sign-up is not available');
            expect(assertDeliverable).not.toHaveBeenCalled();
          } finally {
            assertDeliverable.mockRestore();
          }
          expect(jest.mocked(mockParentApiClient.createSubOrganization)).not.toHaveBeenCalled();
        });

        it('refuses a new passkey sub-org', async () => {
          jest.mocked(mockParentApiClient.createSubOrganization).mockClear();
          jest.mocked(mockParentApiClient.getSubOrgIds).mockResolvedValueOnce({
            organizationIds: [],
          } as any);

          await expect(controller.signIn({
            signinMethod: SigninMethod.PASSKEY,
            challenge: 'challenge',
            attestation: { credentialId: 'new-credential-id' } as any,
          })).rejects.toThrow('Sign-up is not available');
          expect(jest.mocked(mockParentApiClient.createSubOrganization)).not.toHaveBeenCalled();
        });
      });
    });

    it.each([
      ['not a bech32 address', 'dydx1234567890123456789012345678901234567890'],
      ['an account address in uppercase', testConstants.defaultAddress.toUpperCase()],
      ['an address with another prefix', toBech32('inj', new Uint8Array(20))],
      ['a dydx address of 32 bytes', toBech32('dydx', new Uint8Array(32))],
    ])('refuses a dydxAddress that is %s', async (_name: string, dydxAddress: string) => {
      const response = await request(express().use(express.json()).use(turnkeyRouter))
        .post('/uploadAddress')
        .send({ dydxAddress, signature: '0x00' })
        .expect(400);

      expect(JSON.stringify(response.body)).toContain(
        'dydxAddress must be a valid lowercase dydx address',
      );
    });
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
