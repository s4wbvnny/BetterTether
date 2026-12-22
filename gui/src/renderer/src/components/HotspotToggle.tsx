import { useState } from 'react'
import type { HotspotStatus } from '../../../shared/types'

interface Props {
  connected: boolean
  status: HotspotStatus
}

export function HotspotToggle({ connected, status }: Props) {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const toggle = async () => {
    setBusy(true)
    setError(null)
    const result = await window.bettertether.setHotspot(!status.enabled)
    if (!result.ok) setError(result.error ?? 'Could not update Wi-Fi hotspot.')
    setBusy(false)
  }

  const detail = !connected
    ? 'Connect a phone first'
    : busy
      ? status.enabled ? 'Stopping…' : 'Starting…'
      : status.enabled
        ? `Sharing ${status.upstream ?? 'tunnel'} over ${status.shareDevice ?? 'Wi-Fi'}`
        : 'Share this connection with other devices'

  return (
    <div className="flex flex-col items-center gap-1.5 w-full max-w-xs">
      <div className="flex items-center justify-between w-full rounded-xl bg-white/[0.04] border border-white/[0.08] px-3 py-2.5">
        <div className="flex flex-col text-left">
          <span className="text-[12px] text-zinc-200">Wi-Fi Hotspot</span>
          <span className="text-[10px] text-zinc-500">{detail}</span>
        </div>
        <button
          onClick={toggle}
          disabled={!connected || busy}
          title={connected ? 'Toggle Wi-Fi hotspot' : 'Connect a phone first'}
          className={`relative w-10 h-5 rounded-full transition-colors cursor-pointer shrink-0 ml-3 disabled:opacity-40 disabled:cursor-default ${
            status.enabled ? 'bg-emerald-500' : 'bg-zinc-600'
          }`}
        >
          <div
            className={`absolute top-0.5 w-4 h-4 rounded-full bg-white transition-transform ${
              status.enabled ? 'translate-x-5' : 'translate-x-0.5'
            }`}
          />
        </button>
      </div>
      {error && (
        <span className="text-[10px] text-amber-400 text-center leading-snug">{error}</span>
      )}
    </div>
  )
}
