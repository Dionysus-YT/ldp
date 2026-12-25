package parammeta

// ExportCatalog 仅注册当前任务可选择的目录。
type ExportCatalog struct {
	Load                        func() (*Catalog, error)
	SingleTable, DefaultGeneral bool
}

// ExportCatalogs 是命令生成器和工具兼容页共同使用的清单，每次返回独立副本。
func ExportCatalogs() []ExportCatalog {
	return []ExportCatalog{
		{Load: LoadDefault, SingleTable: true},
		{Load: LoadGeneralized, DefaultGeneral: true},
		{Load: LoadCombinedObjectSelection},
		{Load: LoadDDLTextFormats},
		{Load: LoadExpertParameters},
		{Load: LoadSchemaBoolean},
		{Load: LoadOracleObjects},
	}
}
