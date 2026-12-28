import { createHash, randomBytes, randomUUID } from 'crypto';

import { logger, stats } from '@dydxprotocol-indexer/base';
import { TurnkeyUsersTable } from '@dydxprotocol-indexer/postgres';
import {
  TurnkeyApiClient,
  TurnkeyApiTypes,
  v1AuthenticatorParamsV2,
  v1OauthProviderParamsV2,
} from '@turnkey/sdk-server';
import {
  createRemoteJWKSet, decodeJwt, jwtVerify, JWTPayload,
} from 'jose';
import { Address, checksumAddress } from 'viem';

import {
  isRateLimitStoreReady,
  turnkeyNewSuborgGlobalLimiter,
  turnkeyNewSuborgIpLimiter,
} from '../caches/rate-limiters';
import config from '../config';
import { TURNKEY_EMAIL_CUSTOMIZATION } from '../constants';
import { getSmartAccountAddress } from '../helpers/alchemy-helpers';
import {
  CreateSuborgParams,
  GetSuborgParams,
  TurnkeyAuthResponse,
  TurnkeyClientSignature,
  TurnkeyCreateSuborgResponse,
  TurnkeyOtpInitResponse,
  TurnkeyOtpLoginResponse,
  TurnkeyOtpVerifyResponse,
} from '../types';
import { assertEmailDeliverable } from './email-deliverability';
import { TurnkeyError } from './errors';
import { ipRateLimitKey, isIndexerIp } from './utils';

const BASIC_EMAIL_REGEX = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;
const SECONDS_TO_MS_THRESHOLD = 1_000_000_000_000;

// Social sign-in OIDC providers whose tokens are verified before any claim is trusted.
const GOOGLE_ISSUERS: string[] = ['https://accounts.google.com', 'accounts.google.com'];
const APPLE_ISSUER: string = 'https://appleid.apple.com';
const GOOGLE_JWKS = createRemoteJWKSet(new URL('https://www.googleapis.com/oauth2/v3/certs'));
const APPLE_JWKS = createRemoteJWKSet(new URL('https://appleid.apple.com/auth/keys'));

export interface VerifiedOidcClaims {
  email?: string,
  emailVerified: boolean,
  sub: string,
}

export interface ParsedOtpVerificationToken {
  id: string,
  contact: string,
  publicKey: string,
  organizationId: string,
  expMs: number,
}

/**
 * Helper class for Turnkey-specific operations
 */
export class TurnkeyHelpers {
  private turnkeyApiClient: TurnkeyApiClient;

  constructor(turnkeyApiClient: TurnkeyApiClient) {
    this.turnkeyApiClient = turnkeyApiClient;
  }

  /**
   * Generates a random identifier string.
   * Uses crypto.randomUUID() for UUID generation or crypto.randomBytes() for custom-length
   * hex strings.
   *
   * @param type - Type of random string to generate ('uuid' or 'hex')
   * @param bytes - Number of bytes for hex generation (default: 32)
   * @returns A random string
   */
  static generateRandomString(type: 'uuid' | 'hex' = 'uuid', bytes: number = 32): string {
    if (type === 'uuid') {
      return randomUUID();
    }
    return randomBytes(bytes).toString('hex');
  }

  /**
   * Returns the suborgId plus salt if the user exists.
   * Additionally will include the dydxAddress if the user has one uploaded already.
   */
  async getSuborg(p: GetSuborgParams): Promise<TurnkeyCreateSuborgResponse | undefined> {
    if (p.email) {
      const user = await TurnkeyUsersTable.findByEmail(p.email);
      if (user) {
        // return the suborg id and salt.
        return {
          subOrgId: user.suborg_id,
          salt: user.salt,
          dydxAddress: user.dydx_address || '',
        };
      }
      return undefined;
    }

    // if we don't have an email, we need to find the suborg id by oidc token or credential id.
    let suborgId: string;
    if (p.oidcToken) {
      suborgId = await this.getSuborgByOIDCToken(p.oidcToken);
    } else if (p.credentialId) {
      suborgId = await this.getSuborgByCredentialId(p.credentialId);
    } else {
      throw new Error('One of email, oidcToken, or credentialId is required');
    }

    // find it in our table.
    if (suborgId) {
      const user = await TurnkeyUsersTable.findBySuborgId(suborgId);
      if (user) {
        return {
          subOrgId: user?.suborg_id || '',
          salt: user?.salt || '',
          dydxAddress: user?.dydx_address || '',
        };
      }
    }
    return undefined;
  }

  /**
   * Creates a new Turnkey sub-organization and adds the user to the database.
   * Returns the suborgId plus salt.
   *
   * This sets up the suborg within turnkey for the user. Then upon the user
   * signs in, fe will update the dydx address in the database, then delete the
   * dydx user from the user's wallet. Up until that point, there will not be
   * any funds in the user wallet.
   */
  async createSuborg(params: CreateSuborgParams): Promise<TurnkeyCreateSuborgResponse> {
    // v1OauthProviderParamsV2 and v1AuthenticatorParamsV2 are types from @turnkey/sdk-server
    // that define the structure for OAuth providers and authenticator configurations
    const oauthProviders: v1OauthProviderParamsV2[] = [];
    if (params.oidcToken && params.providerName) {
      oauthProviders.push({
        providerName: params.providerName,
        oidcToken: params.oidcToken,
      });
    }

    const authenticators: v1AuthenticatorParamsV2[] = [];
    if (params.authenticatorName && params.challenge && params.attestation) {
      // serialize the attestation object.
      authenticators.push({
        authenticatorName: params.authenticatorName,
        challenge: params.challenge,
        attestation: params.attestation,
      });
    }

    await reserveNewSuborgSlot(params.clientIp);

    const subOrg = await this.turnkeyApiClient.createSubOrganization({
      subOrganizationName: TurnkeyHelpers.generateRandomString('uuid'),
      rootUsers: [
        {
          userName: 'End User',
          userEmail: params.email,
          apiKeys: [],
          authenticators,
          oauthProviders,
        },
        {
          userName: 'API User',
          apiKeys: [
            {
              apiKeyName: 'Bridge API Key',
              publicKey: config.TURNKEY_API_SENDER_PUBLIC_KEY,
              curveType: 'API_KEY_CURVE_P256',
            },
          ],
          authenticators: [],
          oauthProviders: [],
        },
      ],
      rootQuorumThreshold: 1,
      wallet: {
        walletName: 'User Wallet',
        accounts: [
          {
            curve: 'CURVE_SECP256K1',
            pathFormat: 'PATH_FORMAT_BIP32',
            path: "m/44'/60'/0'/0/0",
            addressFormat: 'ADDRESS_FORMAT_ETHEREUM',
          },
          {
            curve: 'CURVE_ED25519',
            pathFormat: 'PATH_FORMAT_BIP32',
            path: "m/44'/501'/0'/0'", // Standard Solana derivation path
            addressFormat: 'ADDRESS_FORMAT_SOLANA',
          },
        ],
      },
      ...(params.verificationToken ? { verificationToken: params.verificationToken } : {}),
      ...(params.clientSignature ? { clientSignature: params.clientSignature } : {}),
    });

    // after creating the orgs, we will need to use the api bridge sender client as
    // parent org api client no longer has permissions to do anything.
    let evmAddress = '';
    let svmAddress = '';
    // smart account address can be derived offchain before we send any user ops.
    // smart account address is needed by the frontend to display the correct
    // deposit address for the avalanche chain since it does not support eip7702.
    let smartAccountAddress = '';
    try {
      for (const address of subOrg.wallet?.addresses || []) {
        if (address.startsWith('0x')) {
          // evm always starts with 0x
          evmAddress = address;
          smartAccountAddress = await getSmartAccountAddress(evmAddress);
          smartAccountAddress = checksumAddress(smartAccountAddress as Address);
        } else {
          // if not evm, then must be svm
          svmAddress = address;
        }
      }
    } catch (e) {
      throw new Error(`Failed to derive smart account address: ${e}`);
    }

    // generate salt. 256 bit random number
    const salt = TurnkeyHelpers.generateRandomString('hex', 32);
    // first add to turnkey_users table
    await TurnkeyUsersTable.create({
      suborg_id: subOrg.subOrganizationId,
      email: params.email,
      svm_address: svmAddress,
      evm_address: evmAddress,
      smart_account_address: smartAccountAddress,
      salt,
      created_at: new Date().toISOString(),
    });

    return {
      subOrgId: subOrg.subOrganizationId,
      salt,
    };
  }

  /**
   * Retrieves the sub-organization ID for a user based on their OIDC token.
   * Makes a remote API call to Turnkey to find the sub-organization.
   * This function assumes every user has only one suborg if they have an account with us.
   *
   * @param oidcToken - The OIDC token from the OAuth provider
   * @returns The sub-organization ID or empty string if not found
   */
  private async getSuborgByOIDCToken(oidcToken: string): Promise<string> {
    const response = await this.turnkeyApiClient.getSubOrgIds({
      organizationId: config.TURNKEY_ORGANIZATION_ID,
      filterType: 'OIDC_TOKEN',
      filterValue: oidcToken,
    });

    return response.organizationIds?.[0] || '';
  }

  /**
   * Retrieves the sub-organization ID for a user based on their credential ID.
   * Makes a remote API call to Turnkey to find the sub-organization.
   * This function assumes every user has only one suborg if they have an account with us.
   *
   * @param credentialId - The credential ID from passkey authentication
   * @returns The sub-organization ID or empty string if not found
   */
  private async getSuborgByCredentialId(credentialId: string): Promise<string> {
    const response = await this.turnkeyApiClient.getSubOrgIds({
      organizationId: config.TURNKEY_ORGANIZATION_ID,
      filterType: 'CREDENTIAL_ID',
      filterValue: credentialId,
    });
    return response.organizationIds?.[0] || '';
  }

  /**
   * Helper method to wrap Turnkey errors with additional context.
   *
   * Remote call failures to Turnkey are handled by wrapping the original error
   * with contextual information about what operation was being performed.
   * This provides better error messages for debugging and user feedback.
   *
   * @param error - The original error from Turnkey API
   * @param contextMessage - Additional context about the operation that failed
   * @returns A wrapped TurnkeyError with enhanced context
   */
  static wrapTurnkeyError(error: unknown, contextMessage: string): TurnkeyError {
    if (error instanceof Error) {
      return new TurnkeyError(
        `${contextMessage}: ${error.message}`,
      );
    }
    return new TurnkeyError(`${contextMessage}: ${String(error)}`);
  }

  /**
   * Performs legacy email credential-bundle authentication with Turnkey.
   * Creates a suborg if it doesn't already exist.
   *
   * @deprecated Retiring January 16, 2027 in favor of initEmailOtp -> verifyEmailOtp ->
   * otpEmailLogin. Kept during rollout for existing web and mobile clients, but the /signin route
   * refuses it unless TURNKEY_LEGACY_EMAIL_SIGNIN_ENABLED is set.
   */
  async emailSignin(
    userEmail: string,
    targetPublicKey: string,
    magicLink?: string,
    clientIp?: string,
  ): Promise<TurnkeyCreateSuborgResponse> {
    // lowercase email address.
    const lowerEmail = userEmail.trim().toLowerCase();
    let suborg: TurnkeyCreateSuborgResponse | undefined = await this.getSuborg({
      email: lowerEmail,
    });
    // Before the sub-org is created, so a refused address costs neither a sub-org nor an email.
    await assertEmailDeliverable(lowerEmail, suborg !== undefined);
    if (!suborg) {
      suborg = await this.createSuborg({
        email: lowerEmail,
        clientIp,
      });
    }

    const magicLinkTemplate = config.TURNKEY_MAGIC_LINK_TEMPLATE || magicLink;
    const emailAuthResponse = await this.turnkeyApiClient.emailAuth({
      email: lowerEmail,
      targetPublicKey,
      sendFromEmailAddress: config.TURNKEY_EMAIL_SENDER_ADDRESS,
      sendFromEmailSenderName: config.TURNKEY_EMAIL_SENDER_NAME,
      emailCustomization: {
        appName: TURNKEY_EMAIL_CUSTOMIZATION.APP_NAME,
        logoUrl: TURNKEY_EMAIL_CUSTOMIZATION.LOGO_URL,
        magicLinkTemplate: magicLinkTemplate ? `${magicLinkTemplate}=%s` : undefined,
      },
      invalidateExisting: true, // Invalidates any existing sessions for this user
      organizationId: suborg.subOrgId,
    });

    return {
      subOrgId: suborg.subOrgId,
      apiKeyId: emailAuthResponse.activity.result.emailAuthResult?.apiKeyId,
      userId: emailAuthResponse.activity.result.emailAuthResult?.userId,
      salt: suborg.salt,
      dydxAddress: suborg.dydxAddress || '',
    };
  }

  /**
   * Initiates an encrypted email OTP attempt under the parent Turnkey organization
   * (ACTIVITY_TYPE_INIT_OTP_V3). Does not create a sub-organization before verification.
   * Refuses addresses that cannot receive the email, as emailSignin does.
   */
  async initEmailOtp(
    userEmail: string,
    clientIp?: string,
  ): Promise<TurnkeyOtpInitResponse> {
    const lowerEmail = userEmail.trim().toLowerCase();
    if (!BASIC_EMAIL_REGEX.test(lowerEmail)) {
      throw new TurnkeyError('Must be a valid email address');
    }
    // Before the OTP is requested, so a refused address is never sent an email.
    const suborg: TurnkeyCreateSuborgResponse | undefined = await this.getSuborg({
      email: lowerEmail,
    });
    await assertEmailDeliverable(lowerEmail, suborg !== undefined);

    const initOtpResponse = await this.turnkeyApiClient.initOtp({
      organizationId: config.TURNKEY_ORGANIZATION_ID,
      otpType: 'OTP_TYPE_EMAIL',
      contact: lowerEmail,
      appName: TURNKEY_EMAIL_CUSTOMIZATION.APP_NAME,
      sendFromEmailAddress: config.TURNKEY_EMAIL_SENDER_ADDRESS,
      sendFromEmailSenderName: config.TURNKEY_EMAIL_SENDER_NAME,
      emailCustomization: {
        logoUrl: TURNKEY_EMAIL_CUSTOMIZATION.LOGO_URL,
        ...(config.TURNKEY_OTP_EMAIL_TEMPLATE_ID
          ? { templateId: config.TURNKEY_OTP_EMAIL_TEMPLATE_ID }
          : {}),
      },
      otpLength: config.TURNKEY_OTP_LENGTH ?? 6,
      alphanumeric: config.TURNKEY_OTP_ALPHANUMERIC ?? false,
      ...(clientIp
        ? { userIdentifier: createHash('sha256').update(clientIp).digest('hex') }
        : {}),
    });

    const otpId = initOtpResponse.otpId ??
      initOtpResponse.activity?.result?.initOtpResultV2?.otpId;
    const otpEncryptionTargetBundle = initOtpResponse.otpEncryptionTargetBundle ??
      initOtpResponse.activity?.result?.initOtpResultV2?.otpEncryptionTargetBundle;
    if (!otpId || !otpEncryptionTargetBundle) {
      throw new TurnkeyError('Failed to initialize email OTP');
    }

    return {
      otpId,
      otpEncryptionTargetBundle,
    };
  }

  /**
   * Verifies a client-encrypted OTP bundle (ACTIVITY_TYPE_VERIFY_OTP_V2) and reports whether an
   * account already exists for the verified email address.
   */
  async verifyEmailOtp(
    otpId: string,
    encryptedOtpBundle: string,
  ): Promise<TurnkeyOtpVerifyResponse> {
    const verifyOtpResponse = await this.turnkeyApiClient.verifyOtp({
      organizationId: config.TURNKEY_ORGANIZATION_ID,
      otpId,
      encryptedOtpBundle,
    });

    const verificationToken = verifyOtpResponse.verificationToken ??
      verifyOtpResponse.activity?.result?.verifyOtpResult?.verificationToken;
    if (!verificationToken) {
      throw new TurnkeyError('Failed to verify email OTP');
    }

    const claims = parseOtpVerificationToken(verificationToken);
    const suborg = await this.getSuborg({ email: claims.contact });

    return {
      verificationToken,
      userExists: suborg !== undefined,
      email: claims.contact,
    };
  }

  /**
   * Completes encrypted email OTP sign-up (ACTIVITY_TYPE_CREATE_SUB_ORGANIZATION_V8, when no
   * sub-organization exists yet) and login (ACTIVITY_TYPE_OTP_LOGIN_V2), returning a session JWT.
   */
  async otpEmailLogin(params: {
    verificationToken: string,
    publicKey: string,
    clientSignature: TurnkeyClientSignature,
    signupClientSignature?: TurnkeyClientSignature,
    clientIp?: string,
  }): Promise<TurnkeyOtpLoginResponse> {
    const claims = parseOtpVerificationToken(params.verificationToken);
    const lowerEmail = claims.contact;

    if (params.clientSignature.publicKey.toLowerCase() !== claims.publicKey.toLowerCase()) {
      throw new TurnkeyError('Client signature public key does not match verification token');
    }

    let suborg: TurnkeyCreateSuborgResponse | undefined = await this.getSuborg({
      email: lowerEmail,
    });

    if (!suborg) {
      if (!params.signupClientSignature) {
        throw new TurnkeyError('signupClientSignature is required for new user signup');
      }
      if (params.signupClientSignature.publicKey.toLowerCase() !== claims.publicKey.toLowerCase()) {
        throw new TurnkeyError(
          'Signup client signature public key does not match verification token',
        );
      }
      suborg = await this.createSuborg({
        email: lowerEmail,
        verificationToken: params.verificationToken,
        clientSignature: params.signupClientSignature,
        clientIp: params.clientIp,
      });
    }

    const otpLoginResponse = await this.turnkeyApiClient.otpLogin({
      organizationId: suborg.subOrgId,
      verificationToken: params.verificationToken,
      publicKey: params.publicKey,
      clientSignature: params.clientSignature,
      invalidateExisting: true,
    });

    const session = otpLoginResponse.session ??
      otpLoginResponse.activity?.result?.otpLoginResult?.session;
    if (!session) {
      throw new TurnkeyError('Failed to create session from OTP login');
    }

    return {
      session,
      organizationId: suborg.subOrgId,
      salt: suborg.salt,
      dydxAddress: suborg.dydxAddress || '',
    };
  }

  /**
   * Performs social OAuth authentication with Turnkey.
   * Creates a suborg if one doesn't already exist, then login with the oidc token.
   */
  async socialSignin(
    provider: string,
    oidcToken: string,
    targetPublicKey: string,
    clientIp?: string,
  ) {
    // Verify the OIDC token (signature, issuer, audience, expiry) and require a verified email
    // before trusting any claim or linking accounts. Turnkey verifies the signature but does not
    // pin the audience, so without this a token minted for another OAuth client - or by another
    // identity provider - could be used to create or take over a sub-organization.
    const claims = await verifyOidcToken(provider, oidcToken);
    const extractedEmail = claims.email;
    if (!extractedEmail || !claims.emailVerified) {
      throw new TurnkeyError('Social sign-in requires a verified email address');
    }

    let suborg: TurnkeyCreateSuborgResponse | undefined = await this.getSuborg({
      oidcToken,
    });

    if (!suborg) {
      suborg = await this.getSuborg({
        email: extractedEmail,
      });
      if (suborg) {
        return {
          alreadyExists: true,
        };
      }
    }

    if (!suborg) {
      suborg = await this.createSuborg({
        providerName: provider,
        oidcToken,
        email: extractedEmail, // Include extracted email when creating suborg
        clientIp,
      });
    }

    const oauthLoginResponse = await this.turnkeyApiClient.oauthLogin({
      oidcToken,
      publicKey: targetPublicKey,
      invalidateExisting: true, // Invalidates any existing sessions for this user
      organizationId: suborg.subOrgId,
    });
    return {
      session: oauthLoginResponse.activity.result.oauthLoginResult?.session,
      salt: suborg.salt,
      dydxAddress: suborg.dydxAddress || '',
    };
  }

  // does not return a session as front end can just call the stampLogin endpoint.
  // front end should just call the stampLogin endpoint and use this signin method
  // as a way to get the salt.
  async passkeySignin(
    challenge: string,
    authenticatorName: string,
    attestation: TurnkeyApiTypes['v1Attestation'],
    clientIp?: string,
  ): Promise<TurnkeyAuthResponse> {
    let suborg: TurnkeyCreateSuborgResponse | undefined = await this.getSuborg({
      credentialId: attestation.credentialId,
    });
    if (!suborg) {
      suborg = await this.createSuborg({
        authenticatorName,
        challenge,
        attestation,
        clientIp,
      });
    }

    return {
      organizationId: suborg.subOrgId,
      salt: suborg.salt,
      dydxAddress: suborg.dydxAddress || '',
    };
  }
}

/**
 * Takes one slot from the caller's and then the global new sub-org budget. The per-network budget
 * (IPv4 address or IPv6 /48) bounds what one network can take, but callers spread over enough
 * networks can still use up the global cap. Fails closed: a Redis error also refuses, because an
 * uncapped burst exhausts the Turnkey org's Create Sub Org limit.
 */
export async function reserveNewSuborgSlot(clientIp?: string): Promise<void> {
  if (!config.RATE_LIMIT_ENABLED) {
    return;
  }
  let limit: 'store' | 'ip' | 'global' = 'store';
  try {
    // rate-limiter-flexible's rejectIfRedisNotReady cannot detect node-redis 2.8, so check here.
    if (!isRateLimitStoreReady()) {
      throw new Error('Rate-limit store not ready');
    }
    limit = 'ip';
    if (clientIp !== undefined && !isIndexerIp(clientIp)) {
      await turnkeyNewSuborgIpLimiter.consume(ipRateLimitKey(clientIp, 48));
    }
    limit = 'global';
    await turnkeyNewSuborgGlobalLimiter.consume('global');
  } catch (error) {
    stats.increment(`${config.SERVICE_NAME}.turnkey_new_suborg_rejected`, 1, {
      reason: error instanceof Error ? 'store_error' : 'cap_reached',
      limit,
    });
    if (error instanceof Error) {
      logger.error({
        at: 'TurnkeyHelpers#reserveNewSuborgSlot',
        message: 'Rate-limit store error, refusing new Turnkey sub-org',
        error,
      });
    } else {
      logger.warning({
        at: 'TurnkeyHelpers#reserveNewSuborgSlot',
        message: 'New Turnkey sub-org limit reached',
        limit,
        clientIp,
      });
    }
    throw new TurnkeyError('Sign-up is temporarily unavailable, please try again later');
  }
}

/**
 * Extracts email from Google OIDC token payload
 * @param oidcToken - The OIDC token from Google
 * @param providerName - The OAuth provider name
 * @returns The email address if found and provider is Google/Apple, otherwise undefined
 */
export function extractEmailFromOidcToken(
  oidcToken: string,
  providerName: string,
): string | undefined {
  // Only extract email from Google/Apple tokens
  if (providerName.toLowerCase() !== 'google' && providerName.toLowerCase() !== 'apple') {
    return undefined;
  }

  try {
    // Use jose library to decode JWT token without verification
    // We don't verify the signature since we just need to extract the email claim
    const payload = decodeJwt(oidcToken);

    // Extract email from token payload
    const email = payload.email;

    if (!email || typeof email !== 'string') {
      logger.warning({
        at: 'TurnkeyHelpers#extractEmailFromOidcToken',
        message: 'Email not found in OIDC token payload',
        hasEmailField: !!payload.email,
      });
      return undefined;
    }

    return email;
  } catch (error) {
    logger.error({
      at: 'TurnkeyHelpers#extractEmailFromOidcToken',
      message: 'Failed to decode OIDC token',
      error: error instanceof Error ? error.message : error,
    });
    return undefined;
  }
}

/**
 * The OAuth client IDs a social sign-in token's `aud` may match, from config. Apple falls back to
 * APPLE_SERVICE_ID, the client id comlink already uses for Apple.
 */
function allowedOidcAudiences(provider: string): string[] {
  const raw: string = provider === 'apple'
    ? (config.APPLE_OAUTH_CLIENT_IDS || config.APPLE_SERVICE_ID)
    : config.GOOGLE_OAUTH_CLIENT_IDS;
  return raw.split(',').map((id) => id.trim()).filter((id) => id.length > 0);
}

/**
 * Verifies a social sign-in OIDC token against the provider's published keys - signature, issuer,
 * audience and expiry - and returns the claims comlink is willing to trust.
 *
 * Turnkey verifies the token's signature when it is used, but it does not pin the audience, so a
 * token minted for a different OAuth client, or by a self-run identity provider, would otherwise
 * be accepted and its unverified `email` used to link accounts. Pinning the audience to our own
 * client ids, and requiring `email_verified`, is what stops a token from another app or provider
 * from creating or taking over a sub-organization.
 *
 * Fails closed: if no audience is configured for the provider, the token is refused.
 */
export async function verifyOidcToken(
  provider: string,
  oidcToken: string,
): Promise<VerifiedOidcClaims> {
  const normalized: string = provider.toLowerCase();
  let jwks: ReturnType<typeof createRemoteJWKSet>;
  let issuer: string | string[];
  if (normalized === 'google') {
    jwks = GOOGLE_JWKS;
    issuer = GOOGLE_ISSUERS;
  } else if (normalized === 'apple') {
    jwks = APPLE_JWKS;
    issuer = APPLE_ISSUER;
  } else {
    throw new TurnkeyError(`Unsupported social sign-in provider: ${provider}`);
  }

  const audience: string[] = allowedOidcAudiences(normalized);
  if (audience.length === 0) {
    logger.error({
      at: 'TurnkeyHelpers#verifyOidcToken',
      message: 'No OAuth client ids configured for provider; refusing social sign-in',
      provider: normalized,
    });
    throw new TurnkeyError('Social sign-in is not available');
  }

  let payload: JWTPayload;
  try {
    ({ payload } = await jwtVerify(oidcToken, jwks, { issuer, audience }));
  } catch (error) {
    throw new TurnkeyError(
      `Invalid ${normalized} token: ${error instanceof Error ? error.message : String(error)}`,
    );
  }

  const email: string | undefined = typeof payload.email === 'string'
    ? payload.email.toLowerCase()
    : undefined;
  // Google sends a boolean; Apple sends the string 'true'.
  const emailVerified: boolean = payload.email_verified === true || payload.email_verified === 'true';
  return {
    email,
    emailVerified,
    sub: typeof payload.sub === 'string' ? payload.sub : '',
  };
}

/**
 * Decodes and validates the structure, contact, organization, and expiry of an enclave-issued
 * Turnkey OTP verification token JWT. Cryptographic signature verification of the token and its
 * bound client signature is enforced by Turnkey on createSubOrganization / otpLogin.
 */
export function parseOtpVerificationToken(
  verificationToken: string,
): ParsedOtpVerificationToken {
  let payload: Record<string, unknown>;
  try {
    payload = decodeJwt(verificationToken);
  } catch (error) {
    throw new TurnkeyError('Invalid OTP verification token');
  }

  const {
    id,
    contact,
    public_key: publicKey,
    organization_id: organizationId,
    exp,
  } = payload;

  if (typeof id !== 'string' || id.length === 0) {
    throw new TurnkeyError('OTP verification token missing id claim');
  }
  if (typeof contact !== 'string' || contact.trim().length === 0) {
    throw new TurnkeyError('OTP verification token missing contact claim');
  }
  const lowerEmail = contact.trim().toLowerCase();
  if (!BASIC_EMAIL_REGEX.test(lowerEmail)) {
    throw new TurnkeyError('OTP verification token contact is not a valid email address');
  }
  if (typeof publicKey !== 'string' || publicKey.length === 0) {
    throw new TurnkeyError('OTP verification token missing public_key claim');
  }
  if (typeof organizationId !== 'string' || organizationId.length === 0) {
    throw new TurnkeyError('OTP verification token missing organization_id claim');
  }
  if (
    config.TURNKEY_ORGANIZATION_ID &&
    organizationId !== config.TURNKEY_ORGANIZATION_ID
  ) {
    throw new TurnkeyError('OTP verification token organization mismatch');
  }
  if (typeof exp !== 'string' && typeof exp !== 'number') {
    throw new TurnkeyError('OTP verification token missing exp claim');
  }
  const rawExp = Number(exp);
  if (!Number.isFinite(rawExp) || rawExp <= 0) {
    throw new TurnkeyError('OTP verification token has invalid exp claim');
  }
  const expMs = rawExp < SECONDS_TO_MS_THRESHOLD ? rawExp * 1_000 : rawExp;
  if (expMs <= Date.now()) {
    throw new TurnkeyError('OTP verification token has expired');
  }

  return {
    id,
    contact: lowerEmail,
    publicKey,
    organizationId,
    expMs,
  };
}
