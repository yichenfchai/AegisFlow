import { describe, expect, it } from 'vitest'
import {
  artifactEmptyText,
  artifactPathLabel,
  artifactShortSha,
  artifactSizeText,
} from './buildArtifacts'

describe('artifactSizeText', () => {
  it('humanizes byte sizes without losing the zero-byte case', () => {
    expect(artifactSizeText(0)).toBe('0 B')
    expect(artifactSizeText(1)).toBe('1 B')
    expect(artifactSizeText(1023)).toBe('1023 B')
    expect(artifactSizeText(1024)).toBe('1 KiB')
    expect(artifactSizeText(1536)).toBe('1.5 KiB')
    expect(artifactSizeText(5 * 1024 * 1024)).toBe('5 MiB')
    expect(artifactSizeText(512 * 1024 * 1024)).toBe('512 MiB')
    expect(artifactSizeText(1024 * 1024 * 1024 * 1024)).toBe('1 TiB')
  })

  it('clamps invalid sizes instead of rendering NaN', () => {
    expect(artifactSizeText(Number.NaN)).toBe('0 B')
    expect(artifactSizeText(-5)).toBe('0 B')
  })
})

describe('artifactShortSha', () => {
  it('shows the first 12 hex characters', () => {
    expect(artifactShortSha('0123456789abcdef0123456789abcdef')).toBe('0123456789ab')
    expect(artifactShortSha('short')).toBe('short')
  })
})

describe('artifactEmptyText', () => {
  it('distinguishes configured-but-unmatched from nothing-configured', () => {
    expect(artifactEmptyText('succeeded', 2)).toBe('未匹配到产物')
    expect(artifactEmptyText('succeeded', 0)).toBe('本次构建没有产物')
    expect(artifactEmptyText('failed', 2)).toBe('本次构建没有产物')
    expect(artifactEmptyText('cancelled', 1)).toBe('本次构建没有产物')
  })
})

describe('artifactPathLabel', () => {
  it('returns the directory part of the workspace-relative path', () => {
    expect(
      artifactPathLabel({
        id: 'a',
        name: 'report.txt',
        path: 'out/report.txt',
        size: 1,
        sha256: '0'.repeat(64),
        createdAt: 1,
        downloadUrl: '/api/v1/builds/b/artifacts/a',
      }),
    ).toBe('out')
    expect(
      artifactPathLabel({
        id: 'a',
        name: 'report.txt',
        path: 'report.txt',
        size: 1,
        sha256: '0'.repeat(64),
        createdAt: 1,
        downloadUrl: '/api/v1/builds/b/artifacts/a',
      }),
    ).toBe('')
  })
})
