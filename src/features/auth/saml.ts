/**
 * SAML 2.0 单点登录的登录页逻辑（增强批次 8）。
 *
 * 与后端契约保持一致：未配置专用环境变量时部署级 SAML 完全关闭，登录页行为
 * 必须与纯密码登录完全一致；因此探针失败也归一为未启用，而不是显示错误或
 * 占位按钮。所有函数都是纯逻辑，便于在 node 环境下做单元测试。
 */
import { safeReturnTo } from './returnTo'

/** 登录页 SAML 入口文案。 */
export const SAML_LOGIN_LABEL = '使用 SAML 单点登录'

const SAML_UNAVAILABLE_TEXT = '单点登录暂时不可用，请稍后重试或使用密码登录'

const SAML_ERROR_TEXT: Readonly<Record<string, string>> = {
  state_expired: '单点登录状态已过期，请重试',
  assertion_invalid: '单点登录响应校验失败，请重试或联系管理员',
  email_missing: '单点登录响应未包含可用邮箱，请联系管理员',
  user_not_found: '账号未开通，请联系管理员',
  user_disabled: '账号已被禁用，请联系管理员',
  tenant_invalid: '工作空间不可用，请联系管理员',
  server_error: SAML_UNAVAILABLE_TEXT,
}

/**
 * 生成同窗口跳转的 SAML 入口。redirect 只允许站内相对路径（复用
 * safeReturnTo），默认 "/"；后端还会再做一次白名单校验，避免登录成功后的
 * 跳转变成开放重定向。
 */
export function samlLoginURL(returnTo: string | null): string {
  return `/saml/login?redirect=${encodeURIComponent(safeReturnTo(returnTo))}`
}

/**
 * 把后端 ACS 重定向携带的 saml_error 映射为中文提示。未知编码退化为通用
 * 文案，绝不渲染后端、断言或 IdP 的原始错误信息。
 */
export function samlErrorMessage(code: string | null | undefined): string | null {
  if (!code) return null
  return SAML_ERROR_TEXT[code] ?? '单点登录失败，请重试或联系管理员'
}
