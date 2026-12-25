import type { DataSourceSummary } from '@/api/browser'

export function isExportEligibleDataSource(source: DataSourceSummary): boolean {
  return source.state === 'ENABLED' && source.lastTestStatus === 'SUCCEEDED'
    && (source.connectionKind === 'ODP' || (source.connectionKind === 'OBSERVER_DIRECT' && !source.clusterName))
}
