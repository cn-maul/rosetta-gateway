import { useEffect, useState, useSyncExternalStore } from 'react'
import { useNavigate } from 'react-router-dom'
import { Button, Input, Label, TextField, toast } from '@heroui/react'
import { api, ApiFail, saveToken, session } from '../api'
import { fmtTokens } from '../fmt'
import type { Stats } from '../types'
import { checkPasswordStrength } from '../password'
import { PageHeader } from '../ui/PageHeader'
import { SectionCard } from '../ui/SectionCard'
import { StatusChip } from '../ui/StatusChip'

export function AccountSettings() {
  const navigate = useNavigate()
  const me = useSyncExternalStore(session.subscribe, session.get)

  const [oldPwd, setOldPwd] = useState('')
  const [newPwd, setNewPwd] = useState('')
  const [confirmPwd, setConfirmPwd] = useState('')
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const [stats, setStats] = useState<Stats | null>(null)

  // 进入页面拉一次实时统计：/me 的配额是登录瞬间快照，页面常开不会更新。
  // 失败时静默保留 me 的值，不弹错。
  useEffect(() => {
    let cancelled = false
    api
      .stats()
      .then((s) => {
        if (!cancelled) setStats(s)
      })
      .catch(() => {})
    return () => {
      cancelled = true
    }
  }, [])

  const submit = async () => {
    if (busy) return
    const strengthErr = checkPasswordStrength(newPwd)
    if (strengthErr) {
      setErr(strengthErr)
      return
    }
    if (newPwd !== confirmPwd) {
      setErr('两次输入的新密码不一致')
      return
    }
    setBusy(true)
    try {
      await api.changeMyPassword(oldPwd, newPwd)
      // 后端改密即撤销会话，本地同步清除，避免继续使用已失效的身份。
      saveToken('')
      session.set({ me: null })
      toast.success('密码已更新，请用新密码重新登录')
      setOldPwd('')
      setNewPwd('')
      setConfirmPwd('')
      await navigate('/login?redirect=/account', { replace: true })
    } catch (e) {
      setErr(e instanceof ApiFail ? e.message : '修改密码失败')
    } finally {
      setBusy(false)
    }
  }

  const quotaTokens = stats?.quota_tokens ?? me.me?.quota_tokens ?? 0
  const usedTokens = stats?.used_tokens ?? me.me?.used_tokens ?? 0
  const quotaExhausted = quotaTokens > 0 && usedTokens >= quotaTokens

  return (
    <div>
      <PageHeader title="账号设置" />
      <div className="flex flex-col gap-4">
      <SectionCard title="Token 配额" description="按 token 计量；0 表示不限">
        <div className="flex flex-wrap items-baseline gap-2.5 text-[13px]">
          <span className="text-muted">已用</span>
          <span className="text-[28px] leading-tight font-semibold tabular-nums">
            {fmtTokens(usedTokens)}
          </span>
          <span className="text-muted tabular-nums">
            / {quotaTokens > 0 ? fmtTokens(quotaTokens) : '不限'}
          </span>
          {quotaExhausted ? <StatusChip tone="err">额度已用尽</StatusChip> : null}
        </div>
        {quotaTokens > 0 ? (
          <div className="bg-default-soft mt-3 h-2 overflow-hidden rounded-full" aria-hidden="true">
            <div
              className={`h-full rounded-full ${quotaExhausted ? 'bg-danger' : 'bg-accent'}`}
              style={{ width: `${Math.max(0, Math.min(100, (usedTokens / quotaTokens) * 100))}%` }}
            />
          </div>
        ) : null}
        <p className="text-muted mt-3 text-[12px] leading-relaxed">
          额度耗尽后请求会被拒绝；如需调整请联系管理员。
        </p>
      </SectionCard>
      <SectionCard title="修改密码" description="修改后需要重新登录">
        <form
          className="flex max-w-[480px] flex-col gap-4.5"
          onSubmit={(e) => {
            e.preventDefault()
            void submit()
          }}
        >
          <TextField aria-label="当前密码" isRequired value={oldPwd} onChange={setOldPwd}>
            <Label>当前密码</Label>
            <Input type="password" autoComplete="current-password" />
          </TextField>
          <TextField aria-label="新密码" isRequired value={newPwd} onChange={setNewPwd}>
            <Label>新密码</Label>
            <Input type="password" autoComplete="new-password" />
            <span className="text-muted text-[11px]">{checkPasswordStrength(newPwd) || '强度符合要求'}</span>
          </TextField>
          <TextField aria-label="确认新密码" isRequired value={confirmPwd} onChange={setConfirmPwd}>
            <Label>确认新密码</Label>
            <Input type="password" autoComplete="new-password" />
          </TextField>
          {err ? (
            <div className="text-danger text-[13px]" role="alert">
              {err}
            </div>
          ) : null}
          <div>
            <Button type="submit" variant="primary" isDisabled={busy}>
              {busy ? '提交中…' : '修改密码'}
            </Button>
          </div>
        </form>
      </SectionCard>
      </div>
    </div>
  )
}
