import { describe, expect, it } from 'vitest'
import {
  MAX_PROJECT_STAGES,
  projectFormError,
  projectStagesError,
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

  it('rejects invalid names: blank, over-long, multi-line, padded and duplicate', () => {
    expect(projectStagesError([{ name: '', command: 'echo x' }])).toBe('阶段 1 名称需为 1-64 字节')
    expect(projectStagesError([{ name: 'n'.repeat(65), command: 'echo x' }])).toBe('阶段 1 名称需为 1-64 字节')
    expect(projectStagesError([{ name: 'a\nb', command: 'echo x' }])).toBe('阶段 1 名称需为单行')
    expect(projectStagesError([{ name: ' build', command: 'echo x' }])).toBe('阶段 1 名称不能有首尾空白')
    expect(
      projectStagesError([
        { name: 'dup', command: 'echo one' },
        { name: 'dup', command: 'echo two' },
      ]),
    ).toBe('阶段名称在同一项目内必须唯一（区分大小写）')
  })

  it('rejects empty, whitespace-only and over-long commands', () => {
    expect(projectStagesError([{ name: 'build', command: '' }])).toBe('阶段 1 命令需为 1-4096 字节且不能为空')
    expect(projectStagesError([{ name: 'build', command: ' \n\t ' }])).toBe('阶段 1 命令需为 1-4096 字节且不能为空')
    expect(projectStagesError([{ name: 'build', command: 'c'.repeat(4097) }])).toBe(
      '阶段 1 命令需为 1-4096 字节且不能为空',
    )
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
