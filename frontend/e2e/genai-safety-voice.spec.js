import { expect, test } from '@playwright/test'

// Safe's voice input (issue #986): sending a dictated report aborts dictation, so the recognizer's
// late events cannot refill the cleared input. A fake SpeechRecognition stands in for the browser's.
test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    window.recognizers = []
    window.SpeechRecognition = class {
      constructor() { window.recognizers.push(this) }
      start() {}
      stop() { setTimeout(() => this.onend?.()) }
      abort() { this.aborted = true }
      say(transcript) {
        const results = [Object.assign([{ transcript }], { isFinal: true })]
        this.onresult?.({ resultIndex: 0, results })
      }
    }
  })
  await page.goto('/genai-solutions/safety/index.html?provider=ollama&base_url=/api/genai/v1/chat/completions')
})

async function say(page, transcript, recognizer = -1) {
  await page.evaluate(([text, index]) => window.recognizers.at(index).say(text), [transcript, recognizer])
}

test('sending a dictated report aborts the recognizer', async ({ page }) => {
  const input = page.locator('#composer-input')
  const mic = page.locator('#mic-button')
  let request
  await page.route('**/api/genai/v1/chat/completions', (route) => {
    request = route.request().postDataJSON()
    route.fulfill({
      contentType: 'text/event-stream',
      body: 'data: {"choices":[{"delta":{"content":"No hazards."}}]}\n\ndata: [DONE]\n\n'
    })
  })

  await mic.click()
  await say(page, 'worker without helmet')
  await page.locator('#send-button').click()

  await expect(page.locator('[data-role="assistant"] .message-content')).toHaveText('No hazards.')
  expect(request.stream).toBe(true)
  expect(request.messages.at(-1)).toEqual({ role: 'user', content: 'worker without helmet' })
  expect(await page.evaluate(() => window.recognizers[0].aborted)).toBe(true)
  await expect(input).toHaveValue('')
  await expect(mic).toHaveAttribute('aria-pressed', 'false')

  // Restart at once, then let the aborted recognizer deliver late events.
  await mic.click()
  await say(page, 'late words', 0)
  await page.evaluate(() => window.recognizers[0].onend?.())
  await expect(input).toHaveValue('')
  await expect(mic).toHaveAttribute('aria-pressed', 'true')
})

test('stopping the mic keeps the dictated text', async ({ page }) => {
  const input = page.locator('#composer-input')
  const mic = page.locator('#mic-button')

  await mic.click()
  await say(page, 'spill near exit')
  await mic.click()

  await expect(mic).toHaveAttribute('aria-pressed', 'false')
  await expect(input).toHaveValue('spill near exit')
})
