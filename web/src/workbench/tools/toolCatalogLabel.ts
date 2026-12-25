// 只缩短页面上的参数目录名称；校验、目录选择与历史快照仍使用完整标识。
export function toolCatalogLabel(id: string): string {
  return id.replace(/^(obloader|obdumper)-\d+\.\d+\.\d+-/, '$1-')
}
