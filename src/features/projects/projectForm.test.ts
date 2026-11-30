import { describe, expect, it } from 'vitest'
import {
  MAX_ARTIFACT_PATHS,
  MAX_CACHE_PATHS,
  MAX_PROJECT_STAGES,
  artifactPathError,
  artifactPathsEqual,
  cachePathError,
  cachePathsEqual,
  projectArtifactPathsError,
  projectCachePathsError,
  projectFormError,
  projectStagesError,
  serializeArtifactPaths,
  serializeCachePaths,
  serializeStages,
  stagesEqual,
  type ProjectFormValues,
  type ProjectStageValue,
} from './projectForm'

function values(overrides: Partial<ProjectFormValues> = {}): ProjectFormValues {
  return {
    name: 'web-api',
    description: '',
    repoUrl: '',
    defaultBranch: 'main',
    buildCommand: 'echo hello',
    stages: [],
    artifactPaths: [],
    cachePaths: [],
    visibility: 'public',
    ...overrides,
  }
}

describe('projectStagesError', () => {
  it('accepts an empty list (legacy single-command mode)', () => {
    expect(projectStagesError([])).toBe('')
  })

  it('accepts ordered stages with multi-line commands and case-sensitive names', () => {
    expect(
      projectStagesError([
        { name: 'Build', command: 'npm ci\nnpm run build' },
        { name: 'build', command: 'npm test' },
        { name: 'package', command: 'tar -czf dist.tar.gz dist' },
      ]),
    ).toBe('')
  })

  it('rejects more than the documented maximum', () => {
    const stages: ProjectStageValue[] = Array.from({ length: MAX_PROJECT_STAGES + 1 }, (_, index) => ({
      name: `stage-${index}`,
      command: 'echo x',
    }))
    expect(projectStagesError(stages)).toBe(`构建阶段最多 ${MAX_PROJECT_STAGES} 个`)
  })

  it('rejects invalid names: blank, over-long, control characters, padded and duplicate', () => {
    expect(projectStagesError([{ name: '', command: 'echo x' }])).toBe('阶段 1 名称需为 1-64 字节')
    expect(projectStagesError([{ name: 'n'.repeat(65), command: 'echo x' }])).toBe('阶段 1 名称需为 1-64 字节')
    expect(projectStagesError([{ name: 'a\nb', command: 'echo x' }])).toBe('阶段 1 名称不能包含控制字符')
    expect(projectStagesError([{ name: 'a\u0000b', command: 'echo x' }])).toBe('阶段 1 名称不能包含控制字符')
    expect(projectStagesError([{ name: 'a\u001bb', command: 'echo x' }])).toBe('阶段 1 名称不能包含控制字符')
    // C1 controls (U+0080-U+009F) are rejected too, like Go unicode.IsControl.
    expect(projectStagesError([{ name: 'a\u0085b', command: 'echo x' }])).toBe('阶段 1 名称不能包含控制字符')
    expect(projectStagesError([{ name: ' build', command: 'echo x' }])).toBe('阶段 1 名称不能有首尾空白')
    expect(
      projectStagesError([
        { name: 'dup', command: 'echo one' },
        { name: 'dup', command: 'echo two' },
      ]),
    ).toBe('阶段名称在同一项目内必须唯一（区分大小写）')
  })

  it('rejects empty, whitespace-only, over-long and NUL-bearing commands but allows tab/newline/CR', () => {
    expect(projectStagesError([{ name: 'build', command: '' }])).toBe('阶段 1 命令需为 1-4096 字节且不能为空')
    expect(projectStagesError([{ name: 'build', command: ' \n\t ' }])).toBe('阶段 1 命令需为 1-4096 字节且不能为空')
    expect(projectStagesError([{ name: 'build', command: 'c'.repeat(4097) }])).toBe(
      '阶段 1 命令需为 1-4096 字节且不能为空',
    )
    expect(projectStagesError([{ name: 'build', command: 'echo\u0000x' }])).toBe(
      '阶段 1 命令不能包含控制字符（换行、回车、制表符除外）',
    )
    expect(projectStagesError([{ name: 'build', command: 'echo\u001bx' }])).toBe(
      '阶段 1 命令不能包含控制字符（换行、回车、制表符除外）',
    )
    expect(projectStagesError([{ name: 'build', command: 'echo\u0085x' }])).toBe(
      '阶段 1 命令不能包含控制字符（换行、回车、制表符除外）',
    )
    expect(projectStagesError([{ name: 'build', command: 'echo one\n\techo two\r\n' }])).toBe('')
  })

  it('accepts a 4096-byte command at the boundary', () => {
    expect(projectStagesError([{ name: 'build', command: 'c'.repeat(4096) }])).toBe('')
  })
})

describe('projectFormError with stages', () => {
  it('does not require buildCommand when stages are configured', () => {
    expect(projectFormError(values({ buildCommand: '', stages: [{ name: 'build', command: 'make' }] }))).toBe('')
  })

  it('still allows a project with neither buildCommand nor stages (triggers fail later)', () => {
    expect(projectFormError(values({ buildCommand: '', stages: [] }))).toBe('')
  })

  it('surfaces the first stage validation error', () => {
    expect(projectFormError(values({ stages: [{ name: 'build', command: '' }] }))).toBe(
      '阶段 1 命令需为 1-4096 字节且不能为空',
    )
  })
})

describe('projectFormError with repository URLs', () => {
  it('accepts https:// and http:// git URLs like the backend project validation', () => {
    expect(projectFormError(values({ repoUrl: 'https://github.com/example/app.git' }))).toBe('')
    expect(projectFormError(values({ repoUrl: 'http://git.internal.example/team/app.git' }))).toBe('')
    expect(projectFormError(values({ repoUrl: 'http://localhost:8080/team/app.git' }))).toBe('')
    expect(projectFormError(values({ repoUrl: 'http://127.0.0.1:3000/team/app.git' }))).toBe('')
  })

  it('accepts the non-http repository forms (no credential can be saved for them)', () => {
    for (const repoUrl of ['git@github.com:example/app.git', 'file:///srv/repos/app', '/srv/repos/app', 'D:\\repos\\app']) {
      expect(projectFormError(values({ repoUrl }))).toBe('')
    }
  })

  it('rejects unsupported schemes, missing hosts and embedded whitespace', () => {
    expect(projectFormError(values({ repoUrl: 'ftp://example.com/app.git' }))).toBe(
      '仓库地址须为 https:// 或 http:// 的 git 地址、git@ 地址、file:/// URL，或部署机上的绝对路径',
    )
    expect(projectFormError(values({ repoUrl: 'https://' }))).toBe(
      '仓库地址须为 https:// 或 http:// 的 git 地址、git@ 地址、file:/// URL，或部署机上的绝对路径',
    )
    expect(projectFormError(values({ repoUrl: 'http://git.example.com/app repo.git' }))).not.toBe('')
  })

  it('rejects inline userinfo because the API echoes repoUrl and credentials belong in the store', () => {
    for (const repoUrl of [
      'https://user:pass@example.com/app.git',
      'https://user@example.com/app.git',
      'http://user:pass@127.0.0.1:8080/app.git',
    ]) {
      expect(projectFormError(values({ repoUrl }))).toBe(
        '仓库地址不能内联用户名或密码；请去掉内联凭据并在项目编辑页保存私有仓库凭据',
      )
    }
    // git@host:path is SSH syntax, not userinfo, and stays valid.
    expect(projectFormError(values({ repoUrl: 'git@github.com:example/app.git' }))).toBe('')
  })

  it('rejects control characters in the single-line build command but allows tab', () => {
    expect(projectFormError(values({ buildCommand: 'echo one\necho two' }))).toBe('构建命令需为单行，最多 512 字节')
    expect(projectFormError(values({ buildCommand: 'echo\u0000x' }))).toBe('构建命令不能包含控制字符（制表符除外）')
    expect(projectFormError(values({ buildCommand: 'echo\u001bx' }))).toBe('构建命令不能包含控制字符（制表符除外）')
    expect(projectFormError(values({ buildCommand: 'echo\tok' }))).toBe('')
  })
})

describe('serializeStages', () => {
  it('trims stage names and commands without changing order', () => {
    expect(
      serializeStages([
        { name: ' build ', command: '  npm ci  ' },
        { name: 'test', command: 'npm test\n' },
      ]),
    ).toEqual([
      { name: 'build', command: 'npm ci' },
      { name: 'test', command: 'npm test' },
    ])
  })

  it('serializes to the documented PATCH payload shape', () => {
    const payload = JSON.stringify({ stages: serializeStages([{ name: ' build ', command: 'echo stage' }]) })
    expect(payload).toBe('{"stages":[{"name":"build","command":"echo stage"}]}')
  })
})

describe('stagesEqual', () => {
  it('compares order-sensitively and ignores nothing', () => {
    const stages = [
      { name: 'build', command: 'make' },
      { name: 'test', command: 'make test' },
    ]
    expect(stagesEqual(stages, stages.map((stage) => ({ ...stage })))).toBe(true)
    expect(stagesEqual(stages, [...stages].reverse())).toBe(false)
    expect(stagesEqual(stages, [{ name: 'build', command: 'make' }])).toBe(false)
    expect(stagesEqual([], [])).toBe(true)
  })
})

describe('artifactPathError (batch H3)', () => {
  it('accepts relative globs with *, ? and **', () => {
    for (const path of ['out/**', 'dist/*.zip', 'logs/app-?.log', 'build/report.txt']) {
      expect(artifactPathError(path)).toBe('')
    }
  })

  it('rejects absolute paths, traversal, backslashes and empty segments', () => {
    expect(artifactPathError('/abs/**')).toBe('产物路径必须是相对于构建工作目录的相对路径')
    expect(artifactPathError('C:/build/**')).toBe('产物路径必须是相对于构建工作目录的相对路径')
    expect(artifactPathError('../outside/**')).toBe("产物路径不能包含 '.' 或 '..' 段")
    expect(artifactPathError('./out/**')).toBe("产物路径不能包含 '.' 或 '..' 段")
    expect(artifactPathError('out\\report.txt')).toBe("产物路径使用 '/' 分隔，不能包含反斜杠")
    expect(artifactPathError('out//report.txt')).toBe('产物路径不能包含空段（连续的 / 或结尾的 /）')
    expect(artifactPathError('out/')).toBe('产物路径不能包含空段（连续的 / 或结尾的 /）')
    expect(artifactPathError('out/\u0001bad')).toBe('产物路径不能包含控制字符')
    // C1 controls are covered too, matching the backend unicode.IsControl check.
    expect(artifactPathError('out/\u0085bad')).toBe('产物路径不能包含控制字符')
  })

  it('rejects blank, over-long and malformed glob patterns', () => {
    expect(artifactPathError('  ')).toBe('产物路径需为 1-256 字节')
    expect(artifactPathError('x'.repeat(257))).toBe('产物路径需为 1-256 字节')
    expect(artifactPathError('out/[unclosed')).toBe('产物路径的 glob 语法不完整（[ ] 或 { } 未闭合）')
    expect(artifactPathError('out/{a,b')).toBe('产物路径的 glob 语法不完整（[ ] 或 { } 未闭合）')
  })
})

describe('projectArtifactPathsError and serialization', () => {
  it('accepts an empty list (no artifact collection)', () => {
    expect(projectArtifactPathsError([])).toBe('')
  })

  it('rejects more than the documented maximum', () => {
    const paths = Array.from({ length: MAX_ARTIFACT_PATHS + 1 }, (_, index) => `dist/${index}/**`)
    expect(projectArtifactPathsError(paths)).toBe(`构建产物路径最多 ${MAX_ARTIFACT_PATHS} 个`)
  })

  it('trims and drops blank rows before sending the PATCH payload', () => {
    expect(serializeArtifactPaths([' out/** ', '  ', 'dist/*.zip'])).toEqual(['out/**', 'dist/*.zip'])
    expect(JSON.stringify({ artifactPaths: serializeArtifactPaths([' out/** ']) })).toBe(
      '{"artifactPaths":["out/**"]}',
    )
  })

  it('compares order-sensitively for the change-only PATCH', () => {
    expect(artifactPathsEqual(['out/**'], ['out/**'])).toBe(true)
    expect(artifactPathsEqual(['out/**', 'dist/**'], ['dist/**', 'out/**'])).toBe(false)
    expect(artifactPathsEqual([], [])).toBe(true)
  })

  it('surfaces the first invalid artifact path through projectFormError', () => {
    expect(projectFormError(values({ artifactPaths: ['out/**', '../escape'] }))).toBe(
      "产物路径不能包含 '.' 或 '..' 段",
    )
  })
})

describe('cachePathError (build cache)', () => {
  it('accepts relative globs with *, ? and **', () => {
    for (const path of ['node_modules/**', '.cache/*.bin', 'build/?.log', 'vendor/pkg/**']) {
      expect(cachePathError(path)).toBe('')
    }
  })

  it('rejects absolute paths, traversal, backslashes, empty segments and controls', () => {
    expect(cachePathError('/abs/**')).toBe('缓存路径必须是相对于构建工作目录的相对路径')
    expect(cachePathError('C:/cache/**')).toBe('缓存路径必须是相对于构建工作目录的相对路径')
    expect(cachePathError('../outside/**')).toBe("缓存路径不能包含 '.' 或 '..' 段")
    expect(cachePathError('./cache/**')).toBe("缓存路径不能包含 '.' 或 '..' 段")
    expect(cachePathError('cache\\payload.bin')).toBe("缓存路径使用 '/' 分隔，不能包含反斜杠")
    expect(cachePathError('cache//payload.bin')).toBe('缓存路径不能包含空段（连续的 / 或结尾的 /）')
    expect(cachePathError('cache/')).toBe('缓存路径不能包含空段（连续的 / 或结尾的 /）')
    expect(cachePathError('cache/\u0001bad')).toBe('缓存路径不能包含控制字符')
    expect(cachePathError('cache/\u0085bad')).toBe('缓存路径不能包含控制字符')
  })

  it('rejects blank, over-long and malformed glob patterns', () => {
    expect(cachePathError('  ')).toBe('缓存路径需为 1-256 字节')
    expect(cachePathError('x'.repeat(257))).toBe('缓存路径需为 1-256 字节')
    expect(cachePathError('cache/[unclosed')).toBe('缓存路径的 glob 语法不完整（[ ] 或 { } 未闭合）')
    expect(cachePathError('cache/{a,b')).toBe('缓存路径的 glob 语法不完整（[ ] 或 { } 未闭合）')
  })
})

describe('projectCachePathsError and serialization', () => {
  it('accepts an empty list (no build cache)', () => {
    expect(projectCachePathsError([])).toBe('')
  })

  it('rejects more than the documented maximum', () => {
    const paths = Array.from({ length: MAX_CACHE_PATHS + 1 }, (_, index) => `cache/${index}/**`)
    expect(projectCachePathsError(paths)).toBe(`构建缓存路径最多 ${MAX_CACHE_PATHS} 个`)
  })

  it('trims and drops blank rows before sending the PATCH payload', () => {
    expect(serializeCachePaths([' node_modules/** ', '  ', '.cache/**'])).toEqual(['node_modules/**', '.cache/**'])
    expect(JSON.stringify({ cachePaths: serializeCachePaths([' node_modules/** ']) })).toBe(
      '{"cachePaths":["node_modules/**"]}',
    )
  })

  it('compares order-sensitively for the change-only PATCH', () => {
    expect(cachePathsEqual(['cache/**'], ['cache/**'])).toBe(true)
    expect(cachePathsEqual(['cache/**', 'dist/**'], ['dist/**', 'cache/**'])).toBe(false)
    expect(cachePathsEqual([], [])).toBe(true)
  })

  it('surfaces the first invalid cache path through projectFormError', () => {
    expect(projectFormError(values({ cachePaths: ['cache/**', '../escape'] }))).toBe(
      "缓存路径不能包含 '.' 或 '..' 段",
    )
  })
})
