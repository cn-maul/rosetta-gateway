import { Suspense, useEffect, useRef, useState, useSyncExternalStore } from 'react'
import { Link, NavLink, Outlet, useLocation, useMatches, useNavigate } from 'react-router-dom'
import { Avatar, Button, Dropdown, Label, toast } from '@heroui/react'
import { Check, ChevronDown, Globe, LogOut, Menu, Moon, Palette, Settings, Sun, UserRound } from 'lucide-react'
import { ApiFail, logout, session } from '../api'
import type { RouteHandle } from '../router'
import { usePalette, useTheme } from './theme'
import { BrandMark } from './BrandMark'
import { loadBranding, useBranding } from './branding'
import { ADMIN_NAV, USER_NAV } from './nav'
import { PageFallback } from './PageFallback'
import { prefetchRoute } from '../pageLoaders'

const PALETTE_SWATCHES = {
  hero: ['#f4f4f5', '#006fee', '#18181b'],
  mist: ['#094067', '#3da9fc', '#d83452'],
  sand: ['#004643', '#f9bc60', '#c53a3a'],
} as const

const compactLayout = window.matchMedia('(width < 56rem)')
const canPopover = Object.hasOwn(HTMLElement.prototype, 'popover')
const subscribeLayout = (change: () => void) => {
  compactLayout.addEventListener('change', change)
  return () => compactLayout.removeEventListener('change', change)
}

export function Shell() {
  const me = useSyncExternalStore(session.subscribe, () => session.get().me)
  const compact = useSyncExternalStore(subscribeLayout, () => compactLayout.matches)
  const admin = me?.is_admin ?? false
  const navigate = useNavigate()
  const { pathname } = useLocation()
  const { dark, toggle } = useTheme()
  const { palette, setPalette } = usePalette()
  const { name } = useBranding()
  const matches = useMatches()
  const page = matches.at(-1)?.handle as RouteHandle | undefined
  const navRef = useRef<HTMLElement>(null)
  const triggerRef = useRef<HTMLButtonElement>(null)
  const contentRef = useRef<HTMLElement>(null)
  const previousPath = useRef(pathname)
  const [open, setOpen] = useState(false)

  useEffect(() => {
    void loadBranding()
  }, [])

  useEffect(() => {
    if (!compact) setOpen(false)
  }, [compact])

  function closeNavigation() {
    if (navRef.current?.hasAttribute('popover')) navRef.current.hidePopover()
    setOpen(false)
  }

  useEffect(() => {
    if (previousPath.current === pathname) return
    previousPath.current = pathname
    closeNavigation()
    contentRef.current?.scrollTo({ top: 0 })
    contentRef.current?.focus({ preventScroll: true })
  }, [pathname])

  const doLogout = async () => {
    try {
      await logout()
    } catch (error) {
      toast.danger(error instanceof ApiFail ? error.message : '登出失败，请重试')
      return
    }
    void navigate('/login')
  }

  return (
    <div className="workspace">
      <Button className="workspace-skip" onPress={() => contentRef.current?.focus()}>
        跳至主要内容
      </Button>
      <Link to="/" className="workspace-brand" aria-label={`${name} · 总览`} onClick={closeNavigation}>
        <BrandMark size={36} />
        <span className="block min-w-0 truncate text-sm font-semibold">{name}</span>
      </Link>

      <header className="workspace-bar">
        <Button
          ref={triggerRef}
          className="workspace-menu-trigger"
          isIconOnly
          variant="ghost"
          aria-label="导航菜单"
          aria-controls="workspace-navigation"
          aria-expanded={compact && open}
          onPress={() => {
            if (canPopover) navRef.current?.togglePopover({ source: triggerRef.current ?? undefined })
            else setOpen((visible) => !visible)
          }}
        >
          <Menu size={19} aria-hidden />
        </Button>
        <span className="workspace-location">{page?.title}</span>
        <div className="ms-auto flex shrink-0 items-center gap-1">
          <Dropdown>
            <Dropdown.Trigger aria-label="切换配色" className="workspace-bar-action grid size-9 place-items-center rounded-lg">
              <Palette size={17} aria-hidden />
            </Dropdown.Trigger>
            <Dropdown.Popover>
              <Dropdown.Menu
                aria-label="配色"
                selectionMode="single"
                disallowEmptySelection
                selectedKeys={[palette]}
                onSelectionChange={(keys) => {
                  if (keys !== 'all') {
                    setPalette(keys.has('sand') ? 'sand' : keys.has('mist') ? 'mist' : 'hero')
                  }
                }}
              >
                <Dropdown.Item id="hero" textValue="HeroUI 原生">
                  <span className="flex items-center gap-1" aria-hidden="true">
                    {PALETTE_SWATCHES.hero.map((color) => (
                      <span key={color} className="size-2.5 rounded-full" style={{ background: color }} />
                    ))}
                  </span>
                  <Label>HeroUI 原生</Label>
                  {palette === 'hero' ? <Check size={14} aria-hidden /> : null}
                </Dropdown.Item>
                <Dropdown.Item id="mist" textValue="海盐蓝">
                  <span className="flex items-center gap-1" aria-hidden="true">
                    {PALETTE_SWATCHES.mist.map((color) => (
                      <span key={color} className="size-2.5 rounded-full" style={{ background: color }} />
                    ))}
                  </span>
                  <Label>海盐蓝</Label>
                  {palette === 'mist' ? <Check size={14} aria-hidden /> : null}
                </Dropdown.Item>
                <Dropdown.Item id="sand" textValue="深青金">
                  <span className="flex items-center gap-1" aria-hidden="true">
                    {PALETTE_SWATCHES.sand.map((color) => (
                      <span key={color} className="size-2.5 rounded-full" style={{ background: color }} />
                    ))}
                  </span>
                  <Label>深青金</Label>
                  {palette === 'sand' ? <Check size={14} aria-hidden /> : null}
                </Dropdown.Item>
              </Dropdown.Menu>
            </Dropdown.Popover>
          </Dropdown>
          <Button isIconOnly variant="ghost" aria-label={dark ? '切换到亮色模式' : '切换到暗色模式'} onPress={toggle}>
            {dark ? <Sun size={17} aria-hidden /> : <Moon size={17} aria-hidden />}
          </Button>
          {me ? (
            <Dropdown>
              <Dropdown.Trigger className="workspace-bar-action workspace-user flex min-h-9 items-center gap-2 rounded-lg px-2" aria-label={`${me.username} · 账号菜单`}>
                <Avatar size="sm"><Avatar.Fallback>{me.username.slice(0, 1)}</Avatar.Fallback></Avatar>
                <span className="hidden max-w-32 truncate text-sm sm:inline">{me.username}</span>
                <ChevronDown size={14} aria-hidden />
              </Dropdown.Trigger>
              <Dropdown.Popover>
                <Dropdown.Menu
                  aria-label="账号与设置"
                  onAction={(key) => {
                    if (key === 'logout') void doLogout()
                  }}
                >
                  <Dropdown.Item id="account" href="#/account" textValue="账号设置">
                    <UserRound size={16} aria-hidden /><Label>账号设置</Label>
                  </Dropdown.Item>
                  {admin ? (
                    <Dropdown.Item id="settings" href="#/settings" textValue="网关设置">
                      <Settings size={16} aria-hidden /><Label>网关设置</Label>
                    </Dropdown.Item>
                  ) : null}
                  {admin ? (
                    <Dropdown.Item id="networks" href="#/networks" textValue="出站代理">
                      <Globe size={16} aria-hidden /><Label>出站代理</Label>
                    </Dropdown.Item>
                  ) : null}
                  <Dropdown.Item id="logout" textValue="退出登录">
                    <LogOut size={16} aria-hidden /><Label>退出登录</Label>
                  </Dropdown.Item>
                </Dropdown.Menu>
              </Dropdown.Popover>
            </Dropdown>
          ) : null}
        </div>
      </header>

      <nav
        id="workspace-navigation"
        ref={navRef}
        aria-label="网关导航"
        className="workspace-nav"
        popover={compact && canPopover ? 'auto' : undefined}
        hidden={compact && !canPopover && !open}
        onToggle={(event) => setOpen(event.newState === 'open')}
        onKeyDown={(event) => {
          if (compact && !canPopover && event.key === 'Escape') {
            closeNavigation()
            triggerRef.current?.focus()
          }
        }}
      >
        {(admin ? ADMIN_NAV : USER_NAV).map((group) => (
          <div className="workspace-nav-group" key={group.label}>
            <p>{group.label}</p>
            <ul>
              {group.items.map(({ to, label, icon: Icon }) => (
                <li key={to}>
                  <NavLink
                    to={to}
                    end={to === '/'}
                    onClick={closeNavigation}
                    onMouseEnter={() => prefetchRoute(to)}
                    onFocus={() => prefetchRoute(to)}
                  >
                    <Icon size={18} strokeWidth={1.75} aria-hidden />
                    {label}
                  </NavLink>
                </li>
              ))}
            </ul>
          </div>
        ))}
        <div className="workspace-version">
          v{__APP_VERSION__} · SDK {__ROSETTA_VERSION__}
        </div>
      </nav>

      <main id="workspace-main" ref={contentRef} tabIndex={-1} className="workspace-main">
        <div className={'mx-auto p-gutter ' + (page?.wide ? '' : 'max-w-app')}>
          <Suspense fallback={<PageFallback />}>
            <Outlet />
          </Suspense>
        </div>
      </main>
    </div>
  )
}
