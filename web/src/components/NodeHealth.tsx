import { useEffect, useState } from 'react'

interface Incident {
  name: string
  uid: string
  state: string
  blocker?: string
  observed_at: string
  conditions: { type: string; reason?: string; eligible_at?: string }[]
}

interface Snapshot {
  cluster: string
  observed_at?: string
  nodes: { name: string; state: string }[] | null
  incidents: Incident[] | null
  events: { id: string; node: string; reason: string; type: string; source?: string; count: number; seen_at: string }[] | null
  repairs: { node: string; pool: string; phase: string }[] | null
  nodes_unavailable: boolean
  events_unavailable: boolean
  repairs_unavailable: boolean
}

const timestamp = (value: string) => new Date(value).toLocaleString()
const label = (value: string) => value.replaceAll('_', ' ')

function ClusterHealth({ report }: { report: Snapshot }) {
  const active = report.nodes?.filter(({ state }) => ['waiting', 'eligible', 'blocked'].includes(state)) ?? []
  return (
    <article className="rounded-xl border border-white/10 bg-white/5 p-4 space-y-4">
      <div className="flex items-baseline justify-between gap-4">
        <h3 className="font-semibold break-all">{report.cluster}</h3>
        <span className="text-sm text-gray-400">{active.length} nodes with repair signals</span>
      </div>
      {report.nodes_unavailable && <p className="text-sm text-amber-300">Node observation unavailable. Showing the last report{report.observed_at && ` from ${timestamp(report.observed_at)}`}.</p>}
      {!report.observed_at && !report.nodes_unavailable && <p className="text-sm text-gray-400">Waiting for the initial node report.</p>}
      {active.length > 0 && (
        <ul className="space-y-1 text-sm">
          {active.map((node) => <li key={node.name}>{node.name} <span className="text-amber-300">· {label(node.state)}</span></li>)}
        </ul>
      )}
      <details open={Boolean(report.repairs?.length)} className="text-sm">
        <summary className="cursor-pointer font-medium">CourtVision reservations ({report.repairs?.length ?? 0})</summary>
        {report.repairs_unavailable && <p className="mt-2 text-amber-300">Reservation data unavailable.</p>}
        <ul className="mt-2 space-y-1 text-gray-300">
          {report.repairs?.map((repair) => <li key={repair.pool}>{repair.node} · {repair.pool} · {label(repair.phase)}</li>)}
        </ul>
      </details>
      <details className="text-sm">
        <summary className="cursor-pointer font-medium">Condition history ({report.incidents?.length ?? 0})</summary>
        <ul className="mt-2 max-h-64 overflow-y-auto space-y-2 text-gray-300">
          {report.incidents?.map((incident, index) => (
            <li key={`${incident.uid}/${incident.observed_at}/${index}`}>
              <div>{incident.name} · {label(incident.state)}{incident.blocker && ` · ${label(incident.blocker)}`}</div>
              <div className="text-gray-400">{timestamp(incident.observed_at)}</div>
              {incident.conditions.map((condition) => (
                <div key={condition.type} className="text-gray-400">
                  {condition.type}{condition.reason && ` · ${condition.reason}`}
                  {condition.eligible_at && incident.state === 'waiting' && ` · eligible after ${timestamp(condition.eligible_at)}`}
                </div>
              ))}
            </li>
          ))}
        </ul>
      </details>
      <details className="text-sm">
        <summary className="cursor-pointer font-medium">Kubernetes warnings and repair events ({report.events?.length ?? 0})</summary>
        {report.events_unavailable && <p className="mt-2 text-amber-300">Kubernetes event data unavailable.</p>}
        <ul className="mt-2 max-h-64 overflow-y-auto space-y-2 text-gray-300">
          {report.events?.map((event) => (
            <li key={event.id}>
              <div>{event.node} · {event.type} · {event.reason} · {event.count}×</div>
              <div className="text-gray-400">{timestamp(event.seen_at)}{event.source && ` · ${event.source}`}</div>
            </li>
          ))}
        </ul>
      </details>
    </article>
  )
}

export default function NodeHealth({ url }: { url: string }) {
  const [reports, setReports] = useState<Snapshot[]>([])
  const [unavailable, setUnavailable] = useState(false)

  useEffect(() => {
    const controller = new AbortController()
    let timer: ReturnType<typeof setTimeout>
    async function refresh() {
      try {
        const response = await fetch(url, { signal: controller.signal })
        if (controller.signal.aborted) return
        if (response.status === 404) {
          setReports([])
          setUnavailable(false)
          return
        }
        if (!response.ok) throw new Error('Could not load node health')
        const data: Snapshot[] = await response.json()
        if (!controller.signal.aborted) {
          setReports(data)
          setUnavailable(false)
        }
      } catch {
        if (!controller.signal.aborted) setUnavailable(true)
      } finally {
        if (!controller.signal.aborted) timer = setTimeout(refresh, 5000)
      }
    }
    void refresh()
    return () => {
      controller.abort()
      clearTimeout(timer)
    }
  }, [url])

  if (reports.length === 0 && !unavailable) return null
  return (
    <section className="mt-6 space-y-4">
      <h2 className="text-lg font-semibold">Node health</h2>
      {unavailable && <p className="text-sm text-amber-300">Could not refresh node health.</p>}
      {reports.map((report) => <ClusterHealth key={report.cluster} report={report} />)}
    </section>
  )
}
