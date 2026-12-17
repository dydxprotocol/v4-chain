const { webcrypto } = require('crypto');

// This file runs before each test file.
if (!global.crypto) {
  global.crypto = webcrypto;
}
