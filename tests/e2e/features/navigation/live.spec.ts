import { expect, test } from '../../core/fixtures/base.fixture'

test.describe('GPT Live', () => {
  test('navigates with media permission, manages voices, and releases media after a session', async ({ page, sidebarPage }) => {
    // Real browser document/peer connection, synthetic media and a fake signaling
    // peer. No microphone device, provider key, or paid OpenAI request is required.
    // 中文：真实浏览器、模拟媒体和上游信令，不访问真实设备或付费 API。
    await page.addInitScript(() => {
      const liveTest = { tracks: [] as MediaStreamTrack[], peers: [] as RTCPeerConnection[], audio: [] as AudioContext[] }
      Object.assign(window, { liveTest })
      navigator.mediaDevices.getUserMedia = async () => {
        const context = new AudioContext()
        liveTest.audio.push(context)
        const stream = context.createMediaStreamDestination().stream
        liveTest.tracks.push(...stream.getTracks())
        return stream
      }
    })
    const voice = { id: 'voice_browser_test', name: 'Browser tutor', prompt: 'Warm' }
    let saved = false
    let created = 0
    await page.route('**/bifrost/live/voices', async route => {
      await route.fulfill({ json: { built_in: ['marin'], custom: saved ? [voice] : [], writable: true } })
    })
    await page.route('**/openai/v1/audio/voices', async route => {
      created++
      saved = true
      await route.fulfill({ status: 201, json: voice })
    })
    await page.route('**/openai/v1/audio/voices/voice_browser_test', async route => {
      saved = false
      await route.fulfill({ json: { id: voice.id, deleted: true } })
    })
    await page.route('**/openai/v1/live/sessions', async route => {
      const offer = route.request().postDataJSON().transport.sdp as string
      const sdp = await page.evaluate(async offer => {
        const { liveTest } = window as unknown as { liveTest: { peers: RTCPeerConnection[] } }
        const peer = new RTCPeerConnection()
        liveTest.peers.push(peer)
        peer.ondatachannel = ({ channel }) => {
          channel.onopen = () => channel.send(JSON.stringify({ type: 'session.started', session: { id: 'live_browser_test' } }))
          channel.onmessage = ({ data }) => {
            if (JSON.parse(data).type === 'session.close') {
              channel.send(JSON.stringify({ type: 'session.closed', usage: { seconds: 1 } }))
            }
          }
        }
        await peer.setRemoteDescription({ type: 'offer', sdp: offer })
        await peer.setLocalDescription(await peer.createAnswer())
        if (peer.iceGatheringState !== 'complete') {
          await new Promise<void>(resolve => {
            peer.addEventListener('icegatheringstatechange', () => {
              if (peer.iceGatheringState === 'complete') resolve()
            })
          })
        }
        return peer.localDescription!.sdp
      }, offer)
      await route.fulfill({ status: 201, json: { session: { id: 'live_browser_test' }, transport: { type: 'webrtc', sdp } } })
    })
    await page.goto('/workspace/dashboard')
    const liveDocument = page.waitForResponse(response => response.request().isNavigationRequest() && new URL(response.url()).pathname === '/workspace/live')
    await page.getByRole('link', { name: 'GPT-Live Playground' }).click()
    expect((await liveDocument).headers()['permissions-policy']).toContain('microphone=(self)')
    await expect(page.getByRole('heading', { name: 'GPT-Live Playground' })).toBeVisible()
    await page.getByTestId('live-voice').click()
    await page.getByRole('option', { name: 'Custom voice ID' }).click()
    await page.getByTestId('live-voice-library').click()
    await expect(page.getByRole('dialog')).toBeVisible()
    await page.getByText('Create voice', { exact: true }).first().click()
    await page.getByLabel('Voice name', { exact: true }).first().fill(voice.name)
    await page.getByLabel('Voice design description').fill(voice.prompt)
    await page.getByTestId('live-voice-create').click()
    await expect(page.getByRole('dialog')).toBeHidden()
    expect(created).toBe(1)
    await expect(page.locator('#live-voice-input')).toHaveValue(voice.id)
    await page.getByTestId('live-voice-library').click()
    await page.getByRole('button', { name: 'Delete upstream voice' }).click()
    await page.getByTestId('live-voice-delete-confirm').click()
    await expect(page.getByText(voice.id, { exact: true })).toHaveCount(0)
    await page.keyboard.press('Escape')
    await expect(page.locator('#live-voice-input')).toHaveValue('')
    await page.getByRole('button', { name: 'Start conversation' }).click()
    await expect(page.getByText('Connected', { exact: true })).toBeVisible()
    await page.getByRole('button', { name: 'End conversation' }).click()
    await expect.poll(() => page.evaluate(() => {
      const { liveTest } = window as unknown as { liveTest: { tracks: MediaStreamTrack[] } }
      return liveTest.tracks.length > 0 && liveTest.tracks.every(track => track.readyState === 'ended')
    })).toBe(true)
    const logsDocument = page.waitForResponse(response => response.request().isNavigationRequest() && new URL(response.url()).pathname === '/workspace/logs')
    await sidebarPage.goToLogs()
    expect((await logsDocument).headers()['permissions-policy']).toContain('microphone=()')
  })
})
