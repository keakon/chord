import assert from 'node:assert/strict';
import test from 'node:test';

import { detectInstallPlatform } from '../src/components/landing/install-platform.ts';

test('detects desktop platforms from their user agents', () => {
  assert.equal(detectInstallPlatform('Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0)', 0), 'macos');
  assert.equal(detectInstallPlatform('Mozilla/5.0 (X11; Linux x86_64)', 0), 'linux');
  assert.equal(detectInstallPlatform('Mozilla/5.0 (Windows NT 10.0; Win64; x64)', 0), 'windows');
});

test('does not mistake mobile devices for the computer that will run Chord', () => {
  assert.equal(detectInstallPlatform('Mozilla/5.0 (Linux; Android 14)', 5), undefined);
  assert.equal(detectInstallPlatform('Mozilla/5.0 (iPhone; CPU iPhone OS 17_0)', 5), undefined);
  assert.equal(detectInstallPlatform('Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0)', 5), undefined);
});

test('does not guess a platform when the browser does not identify a desktop OS', () => {
  assert.equal(detectInstallPlatform('Mozilla/5.0 (compatible; ExampleBot/1.0)', 0), undefined);
});
