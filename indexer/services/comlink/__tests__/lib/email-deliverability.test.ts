import { promises as dns } from 'dns';

import { stats } from '@dydxprotocol-indexer/base';

import config from '../../src/config';
import {
  assertEmailDeliverable,
  EmailRejectReason,
  getEmailRejectReason,
} from '../../src/lib/email-deliverability';
import { TurnkeyError } from '../../src/lib/errors';

function dnsError(code: string): NodeJS.ErrnoException {
  const error: NodeJS.ErrnoException = new Error(code);
  error.code = code;
  return error;
}

describe('email-deliverability', () => {
  const initialConfig = {
    TURNKEY_BLOCKED_EMAIL_DOMAINS: config.TURNKEY_BLOCKED_EMAIL_DOMAINS,
    TURNKEY_BLOCK_DISPOSABLE_EMAIL_DOMAINS: config.TURNKEY_BLOCK_DISPOSABLE_EMAIL_DOMAINS,
    TURNKEY_DISPOSABLE_EMAIL_DOMAIN_EXCEPTIONS: config.TURNKEY_DISPOSABLE_EMAIL_DOMAIN_EXCEPTIONS,
    TURNKEY_BLOCK_EMAIL_ALIASES: config.TURNKEY_BLOCK_EMAIL_ALIASES,
    TURNKEY_EMAIL_MX_CHECK_ENABLED: config.TURNKEY_EMAIL_MX_CHECK_ENABLED,
    TURNKEY_EMAIL_MX_CHECK_TIMEOUT_MS: config.TURNKEY_EMAIL_MX_CHECK_TIMEOUT_MS,
  };
  let resolveMx: jest.SpyInstance;
  let resolve4: jest.SpyInstance;
  let resolve6: jest.SpyInstance;

  beforeEach(() => {
    // Any lookup a test does not expect fails it, and none reaches the network.
    resolveMx = jest.spyOn(dns, 'resolveMx').mockRejectedValue(new Error('unexpected lookup'));
    resolve4 = jest.spyOn(dns, 'resolve4').mockRejectedValue(new Error('unexpected lookup'));
    resolve6 = jest.spyOn(dns, 'resolve6').mockRejectedValue(new Error('unexpected lookup'));
    config.TURNKEY_EMAIL_MX_CHECK_ENABLED = false;
  });

  afterEach(() => {
    Object.assign(config, initialConfig);
    jest.restoreAllMocks();
  });

  describe('reserved domains', () => {
    it.each([
      'user@example.com',
      'user@EXAMPLE.org',
      'user@mail.example.net',
      'user@anything.test',
      'user@host.invalid',
    ])('refuses %s, for existing users too', async (email: string) => {
      expect(await getEmailRejectReason(email, false)).toEqual(EmailRejectReason.RESERVED_DOMAIN);
      expect(await getEmailRejectReason(email, true)).toEqual(EmailRejectReason.RESERVED_DOMAIN);
    });

    it.each([
      'user@notexample.com',
      'user@example.co',
      'user@contest.io',
    ])('does not refuse %s as reserved', async (email: string) => {
      config.TURNKEY_BLOCK_DISPOSABLE_EMAIL_DOMAINS = false;

      expect(await getEmailRejectReason(email, false)).toBeUndefined();
    });
  });

  describe('blocked domains', () => {
    it.each([
      'user@euploading.com',
      'user@Euploading.COM',
      'user@mail.euploading.com',
    ])('refuses %s by default, for existing users too', async (email: string) => {
      expect(await getEmailRejectReason(email, false)).toEqual(EmailRejectReason.BLOCKED_DOMAIN);
      expect(await getEmailRejectReason(email, true)).toEqual(EmailRejectReason.BLOCKED_DOMAIN);
    });

    it('uses the configured list', async () => {
      config.TURNKEY_BLOCKED_EMAIL_DOMAINS = ' Spam.io, ,bots.dev ';

      expect(await getEmailRejectReason('user@spam.io', true))
        .toEqual(EmailRejectReason.BLOCKED_DOMAIN);
      expect(await getEmailRejectReason('user@bots.dev', true))
        .toEqual(EmailRejectReason.BLOCKED_DOMAIN);
      expect(await getEmailRejectReason('user@notspam.io', true)).toBeUndefined();
    });

    it('blocks nothing when the list is empty', async () => {
      config.TURNKEY_BLOCKED_EMAIL_DOMAINS = '';
      config.TURNKEY_BLOCK_DISPOSABLE_EMAIL_DOMAINS = false;

      expect(await getEmailRejectReason('user@euploading.com', false)).toBeUndefined();
    });
  });

  describe('disposable domains', () => {
    it('refuses a sign-up, including from a subdomain', async () => {
      expect(await getEmailRejectReason('user@mailinator.com', false))
        .toEqual(EmailRejectReason.DISPOSABLE_DOMAIN);
      expect(await getEmailRejectReason('user@sub.mailinator.com', false))
        .toEqual(EmailRejectReason.DISPOSABLE_DOMAIN);
    });

    it('allows an existing user', async () => {
      expect(await getEmailRejectReason('user@mailinator.com', true)).toBeUndefined();
    });

    it('allows a sign-up when the check is off', async () => {
      config.TURNKEY_BLOCK_DISPOSABLE_EMAIL_DOMAINS = false;

      expect(await getEmailRejectReason('user@mailinator.com', false)).toBeUndefined();
    });

    it.each([
      'user@duck.com',
      'user@simplelogin.com',
      'user@slmail.me',
      'user@addy.io',
      'user@name.anonaddy.com',
      'user@mozmail.com',
      'user@passmail.net',
    ])('allows a sign-up from the alias service address %s by default', async (email: string) => {
      expect(await getEmailRejectReason(email, false)).toBeUndefined();
    });

    it('refuses alias services when there are no exceptions', async () => {
      config.TURNKEY_DISPOSABLE_EMAIL_DOMAIN_EXCEPTIONS = '';

      expect(await getEmailRejectReason('user@duck.com', false))
        .toEqual(EmailRejectReason.DISPOSABLE_DOMAIN);
    });

    it('uses the configured exceptions', async () => {
      config.TURNKEY_DISPOSABLE_EMAIL_DOMAIN_EXCEPTIONS = ' Mailinator.com ';

      expect(await getEmailRejectReason('user@mailinator.com', false)).toBeUndefined();
      expect(await getEmailRejectReason('user@sub.mailinator.com', false)).toBeUndefined();
      expect(await getEmailRejectReason('user@duck.com', false))
        .toEqual(EmailRejectReason.DISPOSABLE_DOMAIN);
    });

    it('still refuses an exception that is also a blocked domain', async () => {
      config.TURNKEY_BLOCKED_EMAIL_DOMAINS = 'duck.com';

      expect(await getEmailRejectReason('user@duck.com', false))
        .toEqual(EmailRejectReason.BLOCKED_DOMAIN);
    });

    it('still checks the mail server of an exception', async () => {
      config.TURNKEY_EMAIL_MX_CHECK_ENABLED = true;
      resolveMx.mockResolvedValue([{ exchange: '', priority: 0 }]);

      expect(await getEmailRejectReason('user@duck.com', false))
        .toEqual(EmailRejectReason.NO_MAIL_SERVER);
    });

    it('allows common providers', async () => {
      for (const domain of ['gmail.com', 'outlook.com', 'proton.me', 'icloud.com', 'yahoo.com']) {
        expect(await getEmailRejectReason(`user@${domain}`, false)).toBeUndefined();
      }
    });
  });

  describe('plus aliases', () => {
    it.each([
      'user+alias@gmail.com',
      'User+Alias@Gmail.com',
      'user+1@googlemail.com',
      'first.last+dydx@outlook.com',
      'user+a+b@proton.me',
      'user+@gmail.com',
      '+alias@gmail.com',
      '"user+alias"@gmail.com',
    ])('refuses a sign-up from %s', async (email: string) => {
      expect(await getEmailRejectReason(email, false)).toEqual(EmailRejectReason.PLUS_ALIAS);
    });

    it('allows an existing user', async () => {
      expect(await getEmailRejectReason('user+alias@gmail.com', true)).toBeUndefined();
    });

    it('allows a sign-up when the check is off', async () => {
      config.TURNKEY_BLOCK_EMAIL_ALIASES = false;

      expect(await getEmailRejectReason('user+alias@gmail.com', false)).toBeUndefined();
    });

    it.each([
      'user@gmail.com',
      'first.last@gmail.com',
      'first-last@gmail.com',
      'first_last@gmail.com',
    ])('allows a sign-up from %s', async (email: string) => {
      expect(await getEmailRejectReason(email, false)).toBeUndefined();
    });

    it('reports the domain instead when it is refused too', async () => {
      expect(await getEmailRejectReason('user+alias@example.com', false))
        .toEqual(EmailRejectReason.RESERVED_DOMAIN);
      expect(await getEmailRejectReason('user+alias@euploading.com', false))
        .toEqual(EmailRejectReason.BLOCKED_DOMAIN);
      expect(await getEmailRejectReason('user+alias@mailinator.com', false))
        .toEqual(EmailRejectReason.DISPOSABLE_DOMAIN);
    });

    it('does no lookup for an alias', async () => {
      config.TURNKEY_EMAIL_MX_CHECK_ENABLED = true;

      expect(await getEmailRejectReason('user+alias@gmail.com', false))
        .toEqual(EmailRejectReason.PLUS_ALIAS);
      expect(resolveMx).not.toHaveBeenCalled();
    });
  });

  describe('mail server check', () => {
    beforeEach(() => {
      config.TURNKEY_EMAIL_MX_CHECK_ENABLED = true;
    });

    it('allows a domain with an MX record', async () => {
      resolveMx.mockResolvedValue([{ exchange: 'gmail-smtp-in.l.google.com', priority: 10 }]);

      expect(await getEmailRejectReason('user@gmail.com', false)).toBeUndefined();
      expect(resolveMx).toHaveBeenCalledWith('gmail.com');
    });

    it.each(['', '.'])('refuses a domain whose only MX record is null (%p)', async (
      exchange: string,
    ) => {
      resolveMx.mockResolvedValue([{ exchange, priority: 0 }]);

      expect(await getEmailRejectReason('user@gmail.com', false))
        .toEqual(EmailRejectReason.NO_MAIL_SERVER);
      expect(await getEmailRejectReason('user@gmail.com', true))
        .toEqual(EmailRejectReason.NO_MAIL_SERVER);
    });

    it('refuses a domain that does not exist', async () => {
      resolveMx.mockRejectedValue(dnsError('ENOTFOUND'));
      resolve4.mockRejectedValue(dnsError('ENOTFOUND'));
      resolve6.mockRejectedValue(dnsError('ENOTFOUND'));

      expect(await getEmailRejectReason('user@gmial.con', false))
        .toEqual(EmailRejectReason.NO_MAIL_SERVER);
    });

    it('refuses a domain with no MX and no address records', async () => {
      resolveMx.mockRejectedValue(dnsError('ENODATA'));
      resolve4.mockResolvedValue([]);
      resolve6.mockRejectedValue(dnsError('ENODATA'));

      expect(await getEmailRejectReason('user@gmail.com', false))
        .toEqual(EmailRejectReason.NO_MAIL_SERVER);
    });

    it.each([
      ['an IPv4 address', ['192.0.2.1'], dnsError('ENODATA')],
      ['an IPv6 address', dnsError('ENODATA'), ['2001:db8::1']],
    ])('allows a domain with no MX record but %s', async (
      _name: string,
      ipv4: string[] | Error,
      ipv6: string[] | Error,
    ) => {
      resolveMx.mockRejectedValue(dnsError('ENODATA'));
      resolve4.mockImplementation(() => (
        ipv4 instanceof Error ? Promise.reject(ipv4) : Promise.resolve(ipv4)
      ));
      resolve6.mockImplementation(() => (
        ipv6 instanceof Error ? Promise.reject(ipv6) : Promise.resolve(ipv6)
      ));

      expect(await getEmailRejectReason('user@gmail.com', false)).toBeUndefined();
    });

    it.each(['ESERVFAIL', 'ETIMEOUT', 'ECONNREFUSED'])('allows the address when the lookup fails with %s', async (
      code: string,
    ) => {
      const increment = jest.spyOn(stats, 'increment');
      resolveMx.mockRejectedValue(dnsError(code));

      expect(await getEmailRejectReason('user@gmail.com', false)).toBeUndefined();
      expect(increment).toHaveBeenCalledWith('comlink.turnkey_email_mx_check_failed', 1);
    });

    it('allows the address when the address lookup fails', async () => {
      resolveMx.mockRejectedValue(dnsError('ENODATA'));
      resolve4.mockRejectedValue(dnsError('ESERVFAIL'));

      expect(await getEmailRejectReason('user@gmail.com', false)).toBeUndefined();
    });

    it('allows the address when the lookup does not answer in time', async () => {
      config.TURNKEY_EMAIL_MX_CHECK_TIMEOUT_MS = 20;
      resolveMx.mockReturnValue(new Promise(() => {}));

      expect(await getEmailRejectReason('user@gmail.com', false)).toBeUndefined();
    });

    it('does no lookup for a domain already refused', async () => {
      expect(await getEmailRejectReason('user@example.com', false))
        .toEqual(EmailRejectReason.RESERVED_DOMAIN);
      expect(await getEmailRejectReason('user@mailinator.com', false))
        .toEqual(EmailRejectReason.DISPOSABLE_DOMAIN);
      expect(resolveMx).not.toHaveBeenCalled();
    });

    it('does no lookup when the check is off', async () => {
      config.TURNKEY_EMAIL_MX_CHECK_ENABLED = false;

      expect(await getEmailRejectReason('user@gmail.com', false)).toBeUndefined();
      expect(resolveMx).not.toHaveBeenCalled();
    });
  });

  describe('assertEmailDeliverable', () => {
    it('resolves for an address that can be delivered to', async () => {
      await expect(assertEmailDeliverable('user@gmail.com', false)).resolves.toBeUndefined();
    });

    it('throws a TurnkeyError and counts the refusal by reason', async () => {
      const increment = jest.spyOn(stats, 'increment');

      await expect(assertEmailDeliverable('user@example.com', false)).rejects.toThrow(TurnkeyError);
      expect(increment).toHaveBeenCalledWith(
        'comlink.turnkey_email_rejected',
        1,
        { reason: EmailRejectReason.RESERVED_DOMAIN },
      );
    });

    it('tells a sign-up from an alias to use the address without it', async () => {
      const increment = jest.spyOn(stats, 'increment');

      await expect(assertEmailDeliverable('user+alias@gmail.com', false)).rejects.toThrow(
        new TurnkeyError(
          'Email addresses with a "+" alias cannot be used to sign up, please use the address ' +
          'without the alias',
        ),
      );
      expect(increment).toHaveBeenCalledWith(
        'comlink.turnkey_email_rejected',
        1,
        { reason: EmailRejectReason.PLUS_ALIAS },
      );
    });

    it('resolves for an existing user who signed up with an alias', async () => {
      await expect(assertEmailDeliverable('user+alias@gmail.com', true)).resolves.toBeUndefined();
    });
  });
});
