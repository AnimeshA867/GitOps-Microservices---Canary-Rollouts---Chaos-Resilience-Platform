'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const logger = require('../src/logger');

test('logger exposes info, warn, error helpers', () => {
  assert.equal(typeof logger.info, 'function');
  assert.equal(typeof logger.warn, 'function');
  assert.equal(typeof logger.error, 'function');
});

test('api and worker entrypoints exist', () => {
  assert.ok(fs.existsSync(path.join(__dirname, '..', 'src', 'api.js')));
  assert.ok(fs.existsSync(path.join(__dirname, '..', 'src', 'worker.js')));
});
