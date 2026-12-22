import { notification } from './notify.mjs'

process.stdin.resume()
const hookEventName = process.argv[2]
const additionalContext = await notification(hookEventName === 'UserPromptSubmit')
if (additionalContext) console.log(JSON.stringify({ hookSpecificOutput: { hookEventName, additionalContext } }))
