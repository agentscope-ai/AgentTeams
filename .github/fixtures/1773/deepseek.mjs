import assert from 'node:assert/strict'
import { Context } from '@deepseek-ai/cordis'
import { SessionStore } from '@deepseek-ai/dsh-session'
import { ApprovalService } from '@deepseek-ai/dsh-user-approval'
import { createScope } from '@deepseek-ai/dsh-scope'
import { ToolRuntime } from '@deepseek-ai/dsh-tools'
import { SystemPrompt } from '@deepseek-ai/dsh-system-prompt'
import { SandboxBashExecutor } from '@deepseek-ai/dsh-bash-sandbox'
import { LocalSubprocessRuntime } from '@deepseek-ai/dsh-subprocess-local'
import { LocalSandboxProvider } from '@deepseek-ai/dsh-sandbox-local'
import { SandboxPolicyService } from '@deepseek-ai/dsh-sandbox-policy'
import * as shellEnvironment from '@deepseek-ai/dsh-shell-env'
import * as bashTools from '@deepseek-ai/dsh-tool-bash'
import * as filesystemTools from '@deepseek-ai/dsh-tool-fs'
import { SandboxedFileSystem } from '@deepseek-ai/dsh-fs-sandbox'
const ctx = new Context()
const root = process.cwd()
let scoped
    await ctx.plugin(SystemPrompt).await()
    await ctx.plugin(SessionStore).await()
    await ctx.plugin(ApprovalService, { policy: 'ask' }).await()
    ctx.on('approval/request', () => outcome)
    await ctx.plugin(ToolRuntime, { mode: 'native' }).await()
    await ctx.plugin(shellEnvironment).await()
    await ctx.plugin(SandboxPolicyService, { mode: 'workspace-write', workspaceRoot: root }).await()
    await ctx.plugin(LocalSubprocessRuntime).await()
    await ctx.plugin(LocalSandboxProvider, {}).await()
    await ctx.plugin(SandboxBashExecutor, {}).await()
    await ctx.plugin(SandboxedFileSystem, { cwd: root }).await()
    const session = ctx.get('sessions').create('sandbox-fixture', { meta: { cwd: root } })
    session.append('sandbox/mode', { mode: 'workspace-write' })
    session.append('turn/start', { turn: 1 })
    const agent = { session }
    scoped = createScope(ctx, agent)
    await scoped.ctx.plugin(bashTools).await()

const result = await ctx.get('tools').execute({agent, callId:'probe', name:'bash', signal: new AbortController().signal, arguments:{
  command:"agt get workers -o json >/dev/null && printf 'agt-pass-%s' 1773", description:'Read the worker inventory'}})
assert.ok(JSON.stringify(result).includes('agt-pass-1773'), JSON.stringify(result).slice(0,400))
await scoped.dispose()
process.exit(0)
