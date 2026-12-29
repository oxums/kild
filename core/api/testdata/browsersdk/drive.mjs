// Opens the page, presses the button that throws, and waits until Kild has taken the error.
import { chromium } from 'playwright'

const browser = await chromium.launch()
const page = await browser.newPage()
page.on('console', (m) => console.log(m.text()))
await page.goto(process.env.PAGE)
const taken = page.waitForResponse((r) => r.url().includes('/envelope/') && r.request().method() === 'POST' && (r.request().postData() ?? '').includes('"type":"event"'))
await page.click('#buy')
const answer = await taken
if (answer.status() !== 200) throw new Error(`Kild answered ${answer.status()}: ${await answer.text()}`)
await browser.close()
