import '../../../helpers/polyfill/polyfill';

import { stats } from '@dydxprotocol-indexer/base';
import { TurnkeyUserFromDatabase, TurnkeyUsersTable } from '@dydxprotocol-indexer/postgres';
import { TurnkeyApiClient, TurnkeyApiTypes, Turnkey as TurnkeyServerSDK } from '@turnkey/sdk-server';
import express from 'express';
import { matchedData } from 'express-validator';
import {
  Controller, Get, Path, Post, Query, Route, Body, Inject,
} from 'tsoa';
import { Address, checksumAddress, recoverMessageAddress } from 'viem';

import {
  defaultRateLimiter,
  turnkeyIpRateLimiter,
  turnkeyOtpVerifyRateLimiter,
} from '../../../caches/rate-limiters';
import config from '../../../config';
import { addAddressesToAlchemyWebhook } from '../../../helpers/alchemy-helpers';
import { PolicyEngine } from '../../../helpers/policy-engine';
import { AppleHelpers } from '../../../lib/apple-helpers';
import { NotFoundError, TurnkeyError } from '../../../lib/errors';
import { create4xxResponse, handleControllerError } from '../../../lib/helpers';
import { rateLimiterMiddleware } from '../../../lib/rate-limit';
import { extractEmailFromOidcToken, TurnkeyHelpers } from '../../../lib/turnkey-helpers';
import { signinMethodEnabled } from '../../../lib/turnkey-signin-toggle';
import { turnstileMiddleware } from '../../../lib/turnstile';
import { getIpAddr, ipRateLimitKey } from '../../../lib/utils';
import {
  CheckSignInSchema,
  CheckTurnkeyOtpInitSchema,
  CheckTurnkeyOtpVerifySchema,
  CheckTurnkeyOtpLoginSchema,
  CheckUploadDydxAddressSchema,
  CheckAppleLoginRedirectSchema,
  CheckGetDepositPolicySchema,
  CheckSubmitDepositPolicySchema,
} from '../../../lib/validation/schemas';
import { handleValidationErrors } from '../../../request-helpers/error-handler';
import ExportResponseCodeStats from '../../../request-helpers/export-response-code-stats';
import {
  SigninMethod,
  TurnkeyAuthResponse,
  TurnkeyClientSignature,
  TurnkeyOtpInitRequest,
  TurnkeyOtpInitResponse,
  TurnkeyOtpVerifyRequest,
  TurnkeyOtpVerifyResponse,
  TurnkeyOtpLoginRequest,
  TurnkeyOtpLoginResponse,
  AppleLoginRedirectRequest,
  AppleLoginResponse,
  DepositPolicyResponse,
  DepositPolicySignature,
  SubmitDepositPolicyRequest,
  SubmitDepositPolicyResponse,
} from '../../../types';

export const router: express.Router = express.Router();
const controllerName: string = 'turnkey-controller';

/**
 * Request interface for user sign-in operations
 */
interface SignInRequest {
  /**
   * The authentication method to use (EMAIL, SOCIAL, or PASSKEY). EMAIL is retired: use the
   * /turnkey/otp routes instead. Unless it has been switched back on, it is refused with a 400
   * whose error has type EMAIL_SIGNIN_RETIRED.
   */
  signinMethod: SigninMethod,
  /** User's email address (required for EMAIL signin method) */
  userEmail?: string,
  /** Target public key for authentication (required for EMAIL and SOCIAL signin methods) */
  targetPublicKey?: string,
  /** OAuth provider name (required for SOCIAL signin method) */
  provider?: string,
  /** OIDC token from OAuth provider (required for SOCIAL signin method) */
  oidcToken?: string,
  /** Challenge string for passkey authentication (required for PASSKEY signin method) */
  challenge?: string,
  /** Attestation object for passkey authentication (required for PASSKEY signin method) */
  attestation?: TurnkeyApiTypes['v1Attestation'],
  /** Optional magic link template URL for email authentication */
  magicLink?: string,
  /**
   * Cloudflare Turnstile token, checked for the EMAIL signin method. Each token can be used for
   * one request.
   */
  turnstileToken?: string,
}

@Route('turnkey')
export class TurnkeyController extends Controller {
  /** Main Turnkey API client for user authentication and sub-organization management */
  private turnkeyApiClient: TurnkeyApiClient;
  /** Separate Turnkey API client with sender permissions for initiating bridge transactions */
  private bridgeSenderApiClient: TurnkeyApiClient;
  /** Helper class for Turnkey-specific operations */
  private turnkeyHelpers: TurnkeyHelpers;
  /** Policy engine for configuring strict policies */
  private policyEngine: PolicyEngine;

  constructor(turnkeyClient?: TurnkeyApiClient, bridgeSenderTurnkeyClient?: TurnkeyApiClient) {
    super();
    if (turnkeyClient) {
      this.turnkeyApiClient = turnkeyClient;
    } else {
      this.turnkeyApiClient = new TurnkeyServerSDK({
        apiBaseUrl: config.TURNKEY_API_BASE_URL,
        apiPrivateKey: config.TURNKEY_API_PRIVATE_KEY,
        apiPublicKey: config.TURNKEY_API_PUBLIC_KEY,
        defaultOrganizationId: config.TURNKEY_ORGANIZATION_ID,
      }).apiClient();
    }
    // Bridge sender client uses different API keys with sender permissions
    // to initiate bridge transactions on behalf of users
    if (bridgeSenderTurnkeyClient) {
      this.bridgeSenderApiClient = bridgeSenderTurnkeyClient;
    } else {
      this.bridgeSenderApiClient = new TurnkeyServerSDK({
        apiBaseUrl: config.TURNKEY_API_BASE_URL,
        apiPrivateKey: config.TURNKEY_API_SENDER_PRIVATE_KEY,
        apiPublicKey: config.TURNKEY_API_SENDER_PUBLIC_KEY,
        defaultOrganizationId: config.TURNKEY_ORGANIZATION_ID,
      }).apiClient();
    }

    // Initialize the Turnkey helpers with the main API client
    this.turnkeyHelpers = new TurnkeyHelpers(this.turnkeyApiClient);
    this.policyEngine = new PolicyEngine(this.bridgeSenderApiClient);
  }

  /**
   * Uploads the dydx address to the turnkey table.
   *
   * Backend won't have this information when we create account for user since you need signature
   * to derive dydx address. Just wait for fe to uplaod to kick off the policy setup.
   */
  @Post('/uploadAddress')
  async uploadAddress(
    @Body() body: { dydxAddress: string, signature: string },
  ): Promise<{ success: boolean }> {
    const { dydxAddress, signature } = body;
    if (!dydxAddress || !signature) {
      throw new TurnkeyError('dydxAddress and signature are required');
    }

    // Recover the signer from the signed dydxAddress message
    let recovered: Address;
    try {
      recovered = await recoverMessageAddress({ message: dydxAddress, signature: signature as `0x${string}` });
    } catch (err) {
      throw TurnkeyHelpers.wrapTurnkeyError(err, 'Failed to recover address from signature');
    }

    // Try to find user by the recovered address, falling back to lowercase variant.
    const evmAddressChecksum = checksumAddress(recovered);
    const user = await TurnkeyUsersTable.findByEvmAddress(evmAddressChecksum);
    if (!user) {
      throw new TurnkeyError('No user found for recovered EVM address');
    }
    if (user.dydx_address) {
      throw new TurnkeyError('Dydx address already uploaded');
    }

    // Run independent operations in parallel
    await Promise.all([
      // alchemy webhook upload
      addAddressesToAlchemyWebhook(user.evm_address, user.svm_address),
      // Set up the smart accounts now. Deposits are not bridged until the user approves the
      // deposit policy, which names the Injective account they go to.
      this.policyEngine.configurePolicy(user.suborg_id, user.evm_address),
    ]);

    // Remove self from root quorum (depends on policy configuration)
    await this.policyEngine.removeSelfFromRootQuorum(user.suborg_id);

    // Update database with dydx address (final step)
    await TurnkeyUsersTable.updateDydxAddressByEvmAddress(user.evm_address, dydxAddress);

    return { success: true };
  }

  /**
   * Returns what the user has to approve before deposits to their deposit addresses can be
   * bridged to `injectiveAddress`, the Injective account they hold the key for. The service
   * cannot work that account out or make these approvals itself: once an account is set up,
   * only the user can change what the service may sign for them.
   *
   * - `evm.approvals`: for each chain with status ACTION_REQUIRED, sign `typedData` with the
   *   user's EVM key and send the signatures to POST /depositPolicy.
   * - `solana`: with status ACTION_REQUIRED, create `policy` in the user's Turnkey
   *   sub-organization. The policies in `obsoletePolicyIds` can be deleted.
   *
   * Both permit bridging to `injectiveAddress` and nowhere else. Deposits arrive there once
   * they are approved, and the user sends them on to dYdX from it.
   */
  @Get('/depositPolicy/{dydxAddress}')
  async getDepositPolicy(
    @Path() dydxAddress: string,
      @Query() injectiveAddress: string,
  ): Promise<DepositPolicyResponse> {
    return this.policyEngine.getDepositPolicy(
      await TurnkeyController.findUser(dydxAddress),
      injectiveAddress,
    );
  }

  /**
   * Stores the user's signatures of the typed data from GET /depositPolicy/{dydxAddress} for
   * `injectiveAddress`, and that address as the account the user's deposits are bridged to. A
   * signature that is not the user's signature of that typed data is rejected, and nothing is
   * stored.
   */
  @Post('/depositPolicy')
  async submitDepositPolicy(
    @Body() body: SubmitDepositPolicyRequest,
  ): Promise<SubmitDepositPolicyResponse> {
    const user: TurnkeyUserFromDatabase = await TurnkeyController.findUser(body.dydxAddress);
    return {
      approvedChainIds: await this.policyEngine.submitDepositApprovals(
        user,
        body.injectiveAddress,
        body.signatures,
      ),
    };
  }

  private static async findUser(dydxAddress: string): Promise<TurnkeyUserFromDatabase> {
    const user: TurnkeyUserFromDatabase | undefined = await TurnkeyUsersTable.findByDydxAddress(
      dydxAddress,
    );
    if (!user) {
      throw new NotFoundError(`No user found with dydx address: ${dydxAddress}`);
    }
    return user;
  }

  @Post('/signin')
  async signIn(
    @Body() body: SignInRequest,
      @Inject() clientIp?: string,
  ): Promise<TurnkeyAuthResponse> {
    const {
      signinMethod,
      userEmail,
      targetPublicKey,
      provider,
      oidcToken,
      challenge,
      attestation,
      magicLink,
    } = body;
    // Determine authentication method
    if (signinMethod === SigninMethod.EMAIL) {
      if (!userEmail || !targetPublicKey) {
        throw new Error('userEmail and targetPublicKey are required for email signin');
      }
      try {
        const resp = await this.turnkeyHelpers.emailSignin(
          userEmail, targetPublicKey!, magicLink, clientIp,
        );
        if (resp.userId === undefined || resp.apiKeyId === undefined) {
          throw new Error('Could not send email auth bundle');
        }

        return {
          apiKeyId: resp.apiKeyId,
          userId: resp.userId,
          organizationId: resp.subOrgId,
          salt: resp.salt,
          dydxAddress: resp.dydxAddress || '',
        };

      } catch (error) {
        throw TurnkeyHelpers.wrapTurnkeyError(error, 'Email signin failed');
      }
    } else if (signinMethod === SigninMethod.SOCIAL) {
      if (!provider || !oidcToken || !targetPublicKey) {
        throw new Error('provider, oidcToken, and targetPublicKey are required for social signin');
      }
      try {
        const resp = await this.turnkeyHelpers.socialSignin(
          provider, oidcToken, targetPublicKey, clientIp,
        );
        return {
          alreadyExists: resp.alreadyExists,
          session: resp.session,
          salt: resp.salt || '',
          dydxAddress: resp.dydxAddress,
        };
      } catch (error) {
        throw TurnkeyHelpers.wrapTurnkeyError(error, 'Social signin failed');
      }
    } else if (signinMethod === SigninMethod.PASSKEY) {
      if (!challenge || !attestation) {
        throw new Error('Passkey signin requires challenge and attestation.');
      }
      try {
        const resp = await this.turnkeyHelpers.passkeySignin(
          challenge, 'Passkey', attestation, clientIp,
        );
        return {
          organizationId: resp.organizationId,
          salt: resp.salt,
          dydxAddress: resp.dydxAddress || '',
        };
      } catch (error) {
        throw TurnkeyHelpers.wrapTurnkeyError(error, 'Passkey signin failed');
      }
    }
    throw new Error(`Invalid signin method. Must be one of: ${SigninMethod.EMAIL}, ${SigninMethod.SOCIAL}, ${SigninMethod.PASSKEY}`);
  }

  /**
   * Initiates an encrypted email OTP flow (ACTIVITY_TYPE_INIT_OTP_V3).
   * Returns otpId and otpEncryptionTargetBundle for client-side HPKE encryption of the OTP code.
   */
  @Post('/otp/init')
  async initOtp(
    @Body() body: TurnkeyOtpInitRequest,
      @Inject() clientIp?: string,
  ): Promise<TurnkeyOtpInitResponse> {
    if (!body.userEmail) {
      throw new TurnkeyError('userEmail is required');
    }
    try {
      return await this.turnkeyHelpers.initEmailOtp(body.userEmail, clientIp);
    } catch (error) {
      throw TurnkeyHelpers.wrapTurnkeyError(error, 'OTP initialization failed');
    }
  }

  /**
   * Verifies a client-encrypted OTP bundle (ACTIVITY_TYPE_VERIFY_OTP_V2).
   * Returns the enclave-issued verificationToken and whether an account already exists.
   */
  @Post('/otp/verify')
  async verifyOtp(
    @Body() body: TurnkeyOtpVerifyRequest,
  ): Promise<TurnkeyOtpVerifyResponse> {
    if (!body.otpId || !body.encryptedOtpBundle) {
      throw new TurnkeyError('otpId and encryptedOtpBundle are required');
    }
    try {
      return await this.turnkeyHelpers.verifyEmailOtp(body.otpId, body.encryptedOtpBundle);
    } catch (error) {
      throw TurnkeyHelpers.wrapTurnkeyError(error, 'OTP verification failed');
    }
  }

  /**
   * Completes encrypted email OTP login (ACTIVITY_TYPE_OTP_LOGIN_V2), creating a new
   * sub-organization first (ACTIVITY_TYPE_CREATE_SUB_ORGANIZATION_V8) if the user is new.
   */
  @Post('/otp/login')
  async otpLogin(
    @Body() body: TurnkeyOtpLoginRequest,
      @Inject() clientIp?: string,
  ): Promise<TurnkeyOtpLoginResponse> {
    if (!body.verificationToken || !body.publicKey || !body.clientSignature) {
      throw new TurnkeyError('verificationToken, publicKey, and clientSignature are required');
    }
    try {
      return await this.turnkeyHelpers.otpEmailLogin({
        verificationToken: body.verificationToken,
        publicKey: body.publicKey,
        clientSignature: body.clientSignature,
        signupClientSignature: body.signupClientSignature,
        clientIp,
      });
    } catch (error) {
      throw TurnkeyHelpers.wrapTurnkeyError(error, 'OTP login failed');
    }
  }

  /**
   * Handles Apple login redirect from Apple's authorization server
   * Exchanges authorization code for ID token and processes user login/signup
   */
  @Post('/appleLoginRedirect')
  async appleLoginRedirect(
    @Body() body: AppleLoginRedirectRequest,
      @Inject() clientIp?: string,
  ): Promise<AppleLoginResponse> {
    const { state: publicKey, code } = body;

    // Validate Apple configuration
    if (!config.APPLE_TEAM_ID || !config.APPLE_SERVICE_ID ||
      !config.APPLE_KEY_ID || !config.APPLE_PRIVATE_KEY) {
      throw new TurnkeyError('Apple Sign-In configuration is incomplete');
    }

    try {
      // base64 decode the apple private key
      const privKey = Buffer.from(config.APPLE_PRIVATE_KEY, 'base64').toString('utf8');
      // Exchange authorization code for ID token
      const tokenResponse = await AppleHelpers.fetchTokenFromCode(
        code,
        config.APPLE_TEAM_ID,
        config.APPLE_SERVICE_ID,
        config.APPLE_KEY_ID,
        privKey,
      );
      // Extract email from ID token
      const email = extractEmailFromOidcToken(tokenResponse.id_token, 'apple');
      if (!email) {
        throw new TurnkeyError('No email found in Apple ID token');
      }

      // Use social signin with Apple provider
      const socialResponse = await this.turnkeyHelpers.socialSignin(
        'apple',
        tokenResponse.id_token,
        publicKey,
        clientIp,
      );
      // Convert social response to TurnkeyAuthResponse format
      const authResponse: TurnkeyAuthResponse = {
        session: socialResponse.session,
        salt: socialResponse.salt || '',
        dydxAddress: socialResponse.dydxAddress || '',
        alreadyExists: socialResponse.alreadyExists,
      };

      // base64 encode the response payload
      const payloadString = JSON.stringify(authResponse);
      const encodedPayload = Buffer.from(payloadString, 'utf8').toString('base64');

      return {
        success: true,
        encodedPayload,
      };
    } catch (error) {
      return {
        success: false,
        error: error instanceof Error ? error.message : 'Unknown error occurred',
      };
    }
  }
}

const turnkeyIpKey = (_req: express.Request, ipAddr: string): string => ipRateLimitKey(ipAddr);

/**
 * Counts the /signin requests by method, which shows how many clients still use the legacy email
 * method, and refuses that method unless TURNKEY_LEGACY_EMAIL_SIGNIN_ENABLED is set.
 *
 * Register it after validation, so that only the known methods are counted, and before the
 * Turnstile check, so that a refused request does not use up its token.
 */
function legacyEmailSigninMiddleware(
  req: express.Request,
  res: express.Response,
  next: express.NextFunction,
) {
  const signinMethod: SigninMethod = req.body.signinMethod;
  const retired: boolean = signinMethod === SigninMethod.EMAIL &&
    !config.TURNKEY_LEGACY_EMAIL_SIGNIN_ENABLED;
  stats.increment(`${config.SERVICE_NAME}.turnkey_signin`, 1, {
    signin_method: signinMethod,
    retired: String(retired),
  });

  if (retired) {
    // Clients that predate the OTP routes may show this message to the user as it is.
    return create4xxResponse(
      res,
      'Sign-in by email link is no longer available. Please update or refresh the app, then ' +
        'sign in by email again.',
      400,
      { type: 'EMAIL_SIGNIN_RETIRED' },
    );
  }
  return next();
}

// The Turnkey routes fail open while the rate-limit store is down, like other routes, so existing
// users can still sign in during an outage. A new sub-org is still refused then
// (reserveNewSuborgSlot fails closed), so sign-ups stay capped.

router.post(
  '/signin',
  signinMethodEnabled((req: express.Request) => req.body?.signinMethod),
  rateLimiterMiddleware(defaultRateLimiter),
  rateLimiterMiddleware(turnkeyIpRateLimiter, undefined, turnkeyIpKey),
  ...CheckSignInSchema,
  handleValidationErrors,
  ExportResponseCodeStats({ controllerName }),
  legacyEmailSigninMiddleware,
  // Only email sign-in sends an email.
  turnstileMiddleware(
    'signin',
    (req: express.Request) => req.body.signinMethod === SigninMethod.EMAIL,
  ),
  async (req: express.Request, res: express.Response) => {
    const start: number = Date.now();

    try {
      const body = matchedData(req) as {
        signinMethod: SigninMethod,
        userEmail: string,
        targetPublicKey: string,
        magicLink: string,
        provider: string,
        oidcToken: string,
        challenge: string,
        attestation: TurnkeyApiTypes['v1Attestation'],
      };

      const controller: TurnkeyController = new TurnkeyController();

      const response: TurnkeyAuthResponse = await controller.signIn(body, getIpAddr(req));

      return res.send(response);
    } catch (error) {
      return handleControllerError(
        'TurnkeyController POST /signin',
        'Turnkey sign in error',
        error,
        req,
        res,
      );
    } finally {
      stats.timing(
        `${config.SERVICE_NAME}.${controllerName}.post_signin.timing`,
        Date.now() - start,
      );
    }
  },
);

function pickClientSignature(sig: TurnkeyClientSignature): TurnkeyClientSignature {
  return {
    scheme: sig.scheme,
    publicKey: sig.publicKey,
    message: sig.message,
    signature: sig.signature,
  };
}

router.post(
  '/otp/init',
  signinMethodEnabled(SigninMethod.EMAIL),
  rateLimiterMiddleware(defaultRateLimiter),
  rateLimiterMiddleware(turnkeyIpRateLimiter, undefined, turnkeyIpKey),
  ...CheckTurnkeyOtpInitSchema,
  handleValidationErrors,
  ExportResponseCodeStats({ controllerName }),
  turnstileMiddleware('otp_init'),
  async (req: express.Request, res: express.Response) => {
    const start: number = Date.now();
    try {
      const { userEmail } = matchedData(req) as TurnkeyOtpInitRequest;
      const controller: TurnkeyController = new TurnkeyController();
      const response: TurnkeyOtpInitResponse = await controller.initOtp(
        { userEmail },
        getIpAddr(req),
      );
      return res.send(response);
    } catch (error) {
      return handleControllerError(
        'TurnkeyController POST /otp/init',
        'Turnkey OTP init error',
        error,
        req,
        res,
      );
    } finally {
      stats.timing(
        `${config.SERVICE_NAME}.${controllerName}.post_otp_init.timing`,
        Date.now() - start,
      );
    }
  },
);

router.post(
  '/otp/verify',
  signinMethodEnabled(SigninMethod.EMAIL),
  rateLimiterMiddleware(defaultRateLimiter),
  rateLimiterMiddleware(turnkeyOtpVerifyRateLimiter, undefined, turnkeyIpKey),
  ...CheckTurnkeyOtpVerifySchema,
  handleValidationErrors,
  ExportResponseCodeStats({ controllerName }),
  async (req: express.Request, res: express.Response) => {
    const start: number = Date.now();
    try {
      const { otpId, encryptedOtpBundle } = matchedData(req) as TurnkeyOtpVerifyRequest;
      const controller: TurnkeyController = new TurnkeyController();
      const response: TurnkeyOtpVerifyResponse = await controller.verifyOtp({
        otpId,
        encryptedOtpBundle,
      });
      return res.send(response);
    } catch (error) {
      return handleControllerError(
        'TurnkeyController POST /otp/verify',
        'Turnkey OTP verify error',
        error,
        req,
        res,
      );
    } finally {
      stats.timing(
        `${config.SERVICE_NAME}.${controllerName}.post_otp_verify.timing`,
        Date.now() - start,
      );
    }
  },
);

router.post(
  '/otp/login',
  signinMethodEnabled(SigninMethod.EMAIL),
  rateLimiterMiddleware(defaultRateLimiter),
  rateLimiterMiddleware(turnkeyOtpVerifyRateLimiter, undefined, turnkeyIpKey),
  ...CheckTurnkeyOtpLoginSchema,
  handleValidationErrors,
  ExportResponseCodeStats({ controllerName }),
  async (req: express.Request, res: express.Response) => {
    const start: number = Date.now();
    try {
      const {
        verificationToken,
        publicKey,
        clientSignature,
        signupClientSignature,
      } = matchedData(req) as TurnkeyOtpLoginRequest;
      const controller: TurnkeyController = new TurnkeyController();
      const response: TurnkeyOtpLoginResponse = await controller.otpLogin(
        {
          verificationToken,
          publicKey,
          clientSignature: pickClientSignature(clientSignature),
          ...(signupClientSignature !== undefined
            ? { signupClientSignature: pickClientSignature(signupClientSignature) }
            : {}),
        },
        getIpAddr(req),
      );
      return res.send(response);
    } catch (error) {
      return handleControllerError(
        'TurnkeyController POST /otp/login',
        'Turnkey OTP login error',
        error,
        req,
        res,
      );
    } finally {
      stats.timing(
        `${config.SERVICE_NAME}.${controllerName}.post_otp_login.timing`,
        Date.now() - start,
      );
    }
  },
);

router.post(
  '/uploadAddress',
  rateLimiterMiddleware(defaultRateLimiter),
  rateLimiterMiddleware(turnkeyIpRateLimiter, undefined, turnkeyIpKey),
  ...CheckUploadDydxAddressSchema,
  handleValidationErrors,
  ExportResponseCodeStats({ controllerName }),
  async (req: express.Request, res: express.Response) => {
    const start: number = Date.now();
    try {
      const body = matchedData(req) as { dydxAddress: string, signature: string };
      const controller: TurnkeyController = new TurnkeyController();
      const response = await controller.uploadAddress(body);
      return res.send(response);
    } catch (error) {
      return handleControllerError(
        'TurnkeyController POST /uploadAddress',
        'Turnkey uploadAddress error',
        error,
        req,
        res,
      );
    } finally {
      stats.timing(
        `${config.SERVICE_NAME}.${controllerName}.post_uploadAddress.timing`,
        Date.now() - start,
      );
    }
  },
);

router.get(
  '/depositPolicy/:dydxAddress',
  rateLimiterMiddleware(defaultRateLimiter),
  ...CheckGetDepositPolicySchema,
  handleValidationErrors,
  ExportResponseCodeStats({ controllerName }),
  async (req: express.Request, res: express.Response) => {
    const start: number = Date.now();
    try {
      const { dydxAddress, injectiveAddress } = matchedData(req) as {
        dydxAddress: string,
        injectiveAddress: string,
      };
      const controller: TurnkeyController = new TurnkeyController();
      const response: DepositPolicyResponse = await controller.getDepositPolicy(
        dydxAddress,
        injectiveAddress,
      );
      return res.send(response);
    } catch (error) {
      return handleControllerError(
        'TurnkeyController GET /depositPolicy',
        'Turnkey getDepositPolicy error',
        error,
        req,
        res,
      );
    } finally {
      stats.timing(
        `${config.SERVICE_NAME}.${controllerName}.get_depositPolicy.timing`,
        Date.now() - start,
      );
    }
  },
);

router.post(
  '/depositPolicy',
  rateLimiterMiddleware(defaultRateLimiter),
  ...CheckSubmitDepositPolicySchema,
  handleValidationErrors,
  ExportResponseCodeStats({ controllerName }),
  async (req: express.Request, res: express.Response) => {
    const start: number = Date.now();
    try {
      const {
        dydxAddress,
        injectiveAddress,
        signatures,
      } = matchedData(req) as SubmitDepositPolicyRequest;
      const controller: TurnkeyController = new TurnkeyController();
      const response: SubmitDepositPolicyResponse = await controller.submitDepositPolicy({
        dydxAddress,
        injectiveAddress,
        // Only what was validated: an entry may carry other fields.
        signatures: signatures.map(({ chainId, signature }: DepositPolicySignature) => ({
          chainId,
          signature,
        })),
      });
      return res.send(response);
    } catch (error) {
      return handleControllerError(
        'TurnkeyController POST /depositPolicy',
        'Turnkey submitDepositPolicy error',
        error,
        req,
        res,
      );
    } finally {
      stats.timing(
        `${config.SERVICE_NAME}.${controllerName}.post_depositPolicy.timing`,
        Date.now() - start,
      );
    }
  },
);

router.get(
  '/appleLoginRedirect',
  signinMethodEnabled(SigninMethod.SOCIAL),
  rateLimiterMiddleware(defaultRateLimiter),
  ...CheckAppleLoginRedirectSchema,
  handleValidationErrors,
  ExportResponseCodeStats({ controllerName }),
  async (req: express.Request, res: express.Response) => {
    const start: number = Date.now();

    try {
      const query = matchedData(req) as AppleLoginRedirectRequest;
      const controller: TurnkeyController = new TurnkeyController();
      const response = await controller.appleLoginRedirect(query, getIpAddr(req));

      if (response.success && response.encodedPayload) {
        const encodedPayload = encodeURIComponent(response.encodedPayload);
        return res.redirect(`${config.APPLE_APP_SCHEME}:///onboard/turnkey?appleLogin=${encodedPayload}`);
      } else {
        // Handle error case - redirect with error
        const errorUrl = `${config.APPLE_APP_SCHEME}:///onboard/turnkey?error=${encodeURIComponent(response.error || 'Unknown error')}`;
        return res.redirect(errorUrl);
      }
    } catch (error) {
      return handleControllerError(
        'TurnkeyController GET /appleLoginRedirect',
        'Apple login redirect error',
        error,
        req,
        res,
      );
    } finally {
      stats.timing(
        `${config.SERVICE_NAME}.${controllerName}.get_appleLoginRedirect.timing`,
        Date.now() - start,
      );
    }
  },
);
