import { beforeEach, describe, expect, it, vi } from 'vitest'
import {
  deployTasksAPI,
  downloadDeploymentArtifact,
  DEPLOYMENT_STATUS_TEXT,
  type Deployment,
  type DeploymentArtifact,
} from './deployTasks'
import { apiBlobRequest, apiRequest } from '@/stores/session'

vi.mock('@/stores/session', () => ({ apiRequest: vi.fn(), apiBlobRequest: vi.fn() }))

const apiRequestMock = vi.mocked(apiRequest)
const apiBlobMock = vi.mocked(apiBlobRequest)

beforeEach(() => {
  apiRequestMock.mockReset()
  apiBlobMock.mockReset()
})

const artifact: DeploymentArtifact = {
  id: 'artifact-00000000000001',
  name: 'report.txt',
  path: 'out/report.txt',
  size: 15,
  sha256: '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef',
}

const deployment: Deployment = {
  id: 'deployment-0000000000001',
  projectId: 'project-00000000000001',
  targetId: 'target-00000000000001',
  targetName: 'prod',
  targetEndpoint: 'https://example.com',
  targetEnvironment: 'production',
  deploymentNumber: 3,
  status: 'queued',
  version: 'v1.2.3',
  buildId: 'build-00000000000001',
  rollbackOf: '',
  approvalId: '',
  reviewId: '',
  triggeredBy: 'actor',
  detail: '',
  createdAt: 100,
  startedAt: 0,
  finishedAt: 0,
  artifact,
}

describe('deployment artifact contract (batch H4)', () => {
  it('keeps artifact null in the type and JSON for deployments without one', () => {
    const plain: Deployment = { ...deployment, artifact: null }
    expect(plain.artifact).toBeNull()
    expect(JSON.parse(JSON.stringify(plain)).artifact).toBeNull()
    // The field is part of the contract, not optional: the server always
    // serializes it (null when absent) so a client can rely on its presence.
    expect(JSON.stringify(plain)).toContain('"artifact":null')
  })

  it('carries the artifact snapshot fields including an empty id after cleanup', () => {
    const cleaned: Deployment = { ...deployment, artifact: { ...artifact, id: '' } }
    expect(cleaned.artifact?.id).toBe('')
    expect(cleaned.artifact?.name).toBe('report.txt')
    expect(cleaned.artifact?.sha256).toHaveLength(64)
  })

  it('leaves the deployment status vocabulary unchanged', () => {
    expect(Object.keys(DEPLOYMENT_STATUS_TEXT)).toHaveLength(8)
    expect(DEPLOYMENT_STATUS_TEXT.awaiting_approval).toBe('等待审批')
  })
})

describe('deployTasksAPI.create', () => {
  it('sends the optional artifactId with the rest of the deploy input', async () => {
    apiRequestMock.mockResolvedValueOnce(deployment)
    await deployTasksAPI.create('project/1', {
      targetId: 'target-1',
      version: 'v1.2.3',
      buildId: 'build-1',
      artifactId: 'artifact-1',
    })
    expect(apiRequestMock).toHaveBeenCalledWith('/projects/project%2F1/deployments', {
      method: 'POST',
      body: JSON.stringify({
        targetId: 'target-1',
        version: 'v1.2.3',
        buildId: 'build-1',
        artifactId: 'artifact-1',
      }),
    })
  })

  it('omits unselected artifact/build fields from the body', async () => {
    apiRequestMock.mockResolvedValueOnce({ ...deployment, artifact: null })
    await deployTasksAPI.create('project-1', { targetId: 'target-1', version: 'v1' })
    const [, options] = apiRequestMock.mock.calls[0]
    expect(options?.body).toBe(JSON.stringify({ targetId: 'target-1', version: 'v1' }))
  })
})

describe('downloadDeploymentArtifact', () => {
  it('downloads through the existing build-artifact route with a bearer blob request', async () => {
    const blob = new Blob(['hello-artifact'], { type: 'application/octet-stream' })
    apiBlobMock.mockResolvedValueOnce({ blob, headers: new Headers() })
    const result = await downloadDeploymentArtifact(deployment)
    expect(apiBlobMock).toHaveBeenCalledWith(
      '/builds/build-00000000000001/artifacts/artifact-00000000000001',
      { headers: { Accept: 'application/octet-stream' } },
    )
    expect(result?.blob).toBe(blob)
    // The download filename derives from the artifact name, never the URL.
    expect(result?.filename).toBe('report.txt')
  })

  it('returns null when there is no artifact, the row was cleaned up, or the build snapshot is missing', async () => {
    expect(await downloadDeploymentArtifact({ ...deployment, artifact: null })).toBeNull()
    expect(await downloadDeploymentArtifact({ ...deployment, artifact: { ...artifact, id: '' } })).toBeNull()
    expect(await downloadDeploymentArtifact({ ...deployment, buildId: '' })).toBeNull()
    expect(apiBlobMock).not.toHaveBeenCalled()
  })

  it('sanitizes the download filename from a hostile artifact name', async () => {
    apiBlobMock.mockResolvedValueOnce({ blob: new Blob(['x']), headers: new Headers() })
    const result = await downloadDeploymentArtifact({
      ...deployment,
      artifact: { ...artifact, name: 'a/b\\c.txt' },
    })
    expect(result?.filename).toBe('a_b_c.txt')
  })
})
