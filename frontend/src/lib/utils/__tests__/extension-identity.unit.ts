import { describe, it, expect } from 'vitest';
import { identityKey, slugifyAuthor } from '../extension-identity';

describe('extension identity key', () => {
  it('aligns a registry display author with its on-disk namespace dir', () => {
    expect(identityKey('Go Team', 'gopls')).toBe('go-team/gopls');
    expect(identityKey('microsoft', 'typescript-language-server')).toBe(
      identityKey('Microsoft', 'typescript-language-server'),
    );
  });

  it('slugifies: collapses separators, trims trailing ones, keeps _ and .', () => {
    expect(slugifyAuthor('  Rust Analyzer  Project ')).toBe('rust-analyzer-project');
    expect(slugifyAuthor('a..b')).toBe('a..b');
    expect(slugifyAuthor('trailing-')).toBe('trailing');
  });

  it('mirrors the backend authorDir() quirks exactly, blank included', () => {
    // backend/extensions/handler.go authorDir(): blank gives "unknown"; a symbol-only author collapses
    // to "-" and TrimRight leaves "". Both implementations produce the empty segment and the frontend
    // reproduces it, because an identity mismatch counts one extension as two.
    expect(slugifyAuthor(undefined)).toBe('unknown');
    expect(slugifyAuthor('   ')).toBe('unknown');
    expect(slugifyAuthor('!!!')).toBe('');
  });

  it('does NOT merge two different extensions', () => {
    expect(identityKey('softwarerenderer', 'html-preview')).not.toBe(
      identityKey('softwarerenderer', 'markdown-preview'),
    );
  });
});
