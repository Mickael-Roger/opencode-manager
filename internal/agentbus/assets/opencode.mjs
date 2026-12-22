import { notification } from './notify.mjs'

export default async () => ({
  'experimental.chat.system.transform': async (_, output) => {
    output.system.push(await notification(true))
  },
})
