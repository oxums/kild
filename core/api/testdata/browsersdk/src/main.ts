import * as Sentry from '@sentry/browser'
import { totalOf } from './cart'

Sentry.init({ dsn: import.meta.env.VITE_DSN, tracesSampleRate: 1 })

document.getElementById('buy')!.addEventListener('click', () => {
  document.title = String(totalOf([{ name: 'tea', price: { amount: 3 } }, { name: 'cup' }]))
})
