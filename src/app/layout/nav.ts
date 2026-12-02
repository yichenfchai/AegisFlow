export interface NavItem {
  label: string
  to: string
  icon: string
  badge?: number
  /** Admin-only pages are hidden from member/viewer sidebars; the route guard and the API still enforce the role. */
  adminOnly?: boolean
  /** Platform-administrator pages are hidden unless user.isPlatformAdmin; the route guard and the API still enforce it. */
  platformAdminOnly?: boolean
}

export interface NavGroup {
  title: string
  items: NavItem[]
}

/**
 * 侧边栏导航。项目、构建、部署、审查、安全扫描、知识库、审批（管理员）、攻击防御（管理员）、
 * 密钥管理（管理员）、账号安全与用户管理（管理员）为真实接口；自动化审计/策略等其余业务
 * 页面为明确的未实现占位。
 */
export const NAV_GROUPS: NavGroup[] = [
  {
    title: '交付',
    items: [
      { label: '项目列表', to: '/', icon: 'folder_open' },
      { label: '构建流水线', to: '/builds', icon: 'alt_route' },
      { label: '部署记录', to: '/deploys', icon: 'rocket_launch' },
    ],
  },
  {
    title: '质量与安全',
    items: [
      { label: '审查中心', to: '/reviews', icon: 'fact_check' },
      { label: '安全扫描', to: '/scans', icon: 'shield' },
      { label: '审批中心', to: '/approvals', icon: 'how_to_reg', adminOnly: true },
      { label: '知识库', to: '/knowledge', icon: 'menu_book' },
    ],
  },
  {
    title: '运行与治理',
    items: [
      { label: '主机', to: '/hosts', icon: 'dns', adminOnly: true },
      { label: 'Kubernetes', to: '/k8s', icon: 'grid_view', adminOnly: true },
      { label: '部署目标', to: '/deploy-targets', icon: 'dns', adminOnly: true },
      { label: '攻击防御', to: '/defense', icon: 'security', adminOnly: true },
      { label: '自动化审计', to: '/audit', icon: 'policy' },
      { label: '自动化策略', to: '/policies', icon: 'rule' },
      { label: '密钥管理', to: '/keys', icon: 'key', adminOnly: true },
    ],
  },
  {
    // 平台控制台（批次 G2）：部署级租户管理，与租户内角色无关，仅平台管理员
    // （user.isPlatformAdmin）可见；路由守卫与服务端 403 仍会再次校验。
    title: '平台',
    items: [
      { label: '平台控制台', to: '/platform/tenants', icon: 'apartment', platformAdminOnly: true },
    ],
  },
]
