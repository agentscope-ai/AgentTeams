import assert from 'node:assert/strict'
import {createExecTool} from './src/agents/bash-tools.exec-run.ts'
import {loadConfig} from './src/config/config.ts'
const settings = loadConfig().tools?.exec ?? {}
const executor = createExecTool({...settings, allowBackground:false, notifyOnExit:false})
const result = await executor.execute('manager-read-workers', {command:"agt get workers -o json >/dev/null && printf 'agt-pass-%s' 1773", timeoutSeconds:20}, new AbortController().signal)
assert.ok(result.content.some(block => block.text?.includes('agt-pass-1773')), JSON.stringify(result.content).slice(0,300))
