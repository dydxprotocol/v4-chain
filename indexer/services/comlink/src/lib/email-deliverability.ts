import { MxRecord, promises as dns } from 'dns';

import { logger, stats } from '@dydxprotocol-indexer/base';
import { blacklist as getDisposableDomains } from 'mailchecker';

import config from '../config';
import { TurnkeyError } from './errors';

export enum EmailRejectReason {
  RESERVED_DOMAIN = 'reserved_domain',
  BLOCKED_DOMAIN = 'blocked_domain',
  DISPOSABLE_DOMAIN = 'disposable_domain',
  PLUS_ALIAS = 'plus_alias',
  NO_MAIL_SERVER = 'no_mail_server',
}

const REFUSED_MESSAGE: string = 'Sign-in emails cannot be sent to this address, please use a ' +
  'different email address';
const PLUS_ALIAS_REFUSED_MESSAGE: string = 'Email addresses with a "+" alias cannot be used to ' +
  'sign up, please use the address without the alias';

// Names set aside for documentation and testing (RFC 2606, RFC 6761). Nobody receives mail there.
const RESERVED_DOMAINS: string[] = [
  'example.com',
  'example.net',
  'example.org',
  'example',
  'invalid',
  'localhost',
  'test',
];

// DNS errors that mean the name has no such record, as opposed to a lookup that failed.
const NO_RECORD_CODES: string[] = ['ENOTFOUND', 'ENODATA'];

const disposableDomains: Set<string> = getDisposableDomains();

function getDomain(email: string): string {
  return email.slice(email.lastIndexOf('@') + 1).trim().toLowerCase().replace(/\.$/, '');
}

// `domain` and each of its parent domains, e.g. a.b.com -> [a.b.com, b.com, com].
function domainAndParents(domain: string): string[] {
  const labels: string[] = domain.split('.');
  return labels.map((_label: string, i: number) => labels.slice(i).join('.'));
}

function parseDomainList(commaSeparated: string): string[] {
  return commaSeparated
    .split(',')
    .map((domain: string) => domain.trim().toLowerCase())
    .filter((domain: string) => domain !== '');
}

// Whether the domain is on the disposable list and not one of the configured exceptions.
function isDisposable(candidates: string[]): boolean {
  if (!candidates.some((candidate: string) => disposableDomains.has(candidate))) {
    return false;
  }
  const exceptions: string[] = parseDomainList(config.TURNKEY_DISPOSABLE_EMAIL_DOMAIN_EXCEPTIONS);
  return !candidates.some((candidate: string) => exceptions.includes(candidate));
}

// Whether the address is a plus alias, e.g. user+tag@gmail.com, which Gmail and most other
// providers deliver to user@gmail.com.
function isPlusAlias(email: string): boolean {
  return email.slice(0, email.lastIndexOf('@')).includes('+');
}

async function hasRecords(lookup: Promise<unknown[]>): Promise<boolean> {
  try {
    return (await lookup).length > 0;
  } catch (error) {
    if (NO_RECORD_CODES.includes((error as NodeJS.ErrnoException).code ?? '')) {
      return false;
    }
    throw error;
  }
}

/**
 * Whether DNS names a server that accepts mail for `domain`. Throws when a lookup fails for any
 * reason other than the record not existing.
 */
async function hasMailServer(domain: string): Promise<boolean> {
  let mxRecords: MxRecord[] = [];
  try {
    mxRecords = await dns.resolveMx(domain);
  } catch (error) {
    if (!NO_RECORD_CODES.includes((error as NodeJS.ErrnoException).code ?? '')) {
      throw error;
    }
  }
  if (mxRecords.length > 0) {
    // An MX record with an empty exchange says the domain accepts no mail (RFC 7505).
    return mxRecords.some((record: MxRecord) => record.exchange !== '' && record.exchange !== '.');
  }
  // Without MX records, mail is delivered to the domain's own address (RFC 5321 section 5.1).
  if (await hasRecords(dns.resolve4(domain))) {
    return true;
  }
  return hasRecords(dns.resolve6(domain));
}

function withTimeout<T>(call: Promise<T>, timeoutMs: number): Promise<T> {
  let timer: NodeJS.Timeout | undefined;
  const timeout: Promise<never> = new Promise((_resolve, reject) => {
    timer = setTimeout(() => reject(new Error(`No answer within ${timeoutMs} ms`)), timeoutMs);
  });
  return Promise.race([call, timeout]).finally(() => clearTimeout(timer));
}

/**
 * A DNS failure or timeout counts as having a mail server: refusing then would keep real users
 * from signing in whenever the resolver has trouble.
 */
async function lacksMailServer(domain: string): Promise<boolean> {
  try {
    return !(await withTimeout(hasMailServer(domain), config.TURNKEY_EMAIL_MX_CHECK_TIMEOUT_MS));
  } catch (error) {
    stats.increment(`${config.SERVICE_NAME}.turnkey_email_mx_check_failed`, 1);
    logger.warning({
      at: 'email-deliverability#lacksMailServer',
      message: 'Mail server lookup failed, allowing the address',
      domain,
      error: error instanceof Error ? error.message : error,
    });
    return false;
  }
}

/**
 * Returns why a sign-in email to `email` should not be sent, or undefined if it may be sent.
 * `email` must already be a syntactically valid address.
 */
export async function getEmailRejectReason(
  email: string,
  isExistingUser: boolean,
): Promise<EmailRejectReason | undefined> {
  const domain: string = getDomain(email);
  const candidates: string[] = domainAndParents(domain);

  if (candidates.some((candidate: string) => RESERVED_DOMAINS.includes(candidate))) {
    return EmailRejectReason.RESERVED_DOMAIN;
  }
  const blockedDomains: string[] = parseDomainList(config.TURNKEY_BLOCKED_EMAIL_DOMAINS);
  if (candidates.some((candidate: string) => blockedDomains.includes(candidate))) {
    return EmailRejectReason.BLOCKED_DOMAIN;
  }
  // The disposable list is large and maintained elsewhere, so it can list a provider that a real
  // user signed up with. Refusing that user would lock them out of their wallet, so the list only
  // applies to sign-ups.
  if (
    config.TURNKEY_BLOCK_DISPOSABLE_EMAIL_DOMAINS &&
    !isExistingUser &&
    isDisposable(candidates)
  ) {
    return EmailRejectReason.DISPOSABLE_DOMAIN;
  }
  // One inbox has any number of aliases, and each would be a separate account. A user who
  // already signed up with an alias keeps it: refusing them would lock them out of their wallet.
  if (config.TURNKEY_BLOCK_EMAIL_ALIASES && !isExistingUser && isPlusAlias(email)) {
    return EmailRejectReason.PLUS_ALIAS;
  }
  if (config.TURNKEY_EMAIL_MX_CHECK_ENABLED && await lacksMailServer(domain)) {
    return EmailRejectReason.NO_MAIL_SERVER;
  }
  return undefined;
}

/**
 * Throws a TurnkeyError if a sign-in email to `email` would not be delivered, or `email` may not
 * be used to sign up, so that the email is never sent.
 */
export async function assertEmailDeliverable(
  email: string,
  isExistingUser: boolean,
): Promise<void> {
  const reason: EmailRejectReason | undefined = await getEmailRejectReason(email, isExistingUser);
  if (reason === undefined) {
    return;
  }
  stats.increment(`${config.SERVICE_NAME}.turnkey_email_rejected`, 1, { reason });
  logger.info({
    at: 'email-deliverability#assertEmailDeliverable',
    message: 'Refused to send a sign-in email',
    domain: getDomain(email),
    reason,
    isExistingUser,
  });
  throw new TurnkeyError(
    reason === EmailRejectReason.PLUS_ALIAS ? PLUS_ALIAS_REFUSED_MESSAGE : REFUSED_MESSAGE,
  );
}
