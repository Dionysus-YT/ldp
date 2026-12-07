import { reactive, toRef, type UnwrapNestedRefs } from 'vue'
import type { ExportWizard } from './useExportWizard'

// 各步骤只声明自己消费的字段与意图；所有字段仍引用向导的唯一表单。
export type ExportSourceStepModel = Pick<UnwrapNestedRefs<ExportWizard>, 'sourceKeyword' | 'fieldPrefix' | 'sourceEnvironment' | 'sourceLoadFailure' | 'loadSources' | 'loadingSources' | 'eligibleSources' | 'sources' | 'router' | 'visibleSources' | 'selectedDataSourceID' | 'derivedDraftBindingLocked' | 'selectedSource' | 'selectSource'>

// 对象步骤按事实所有者消费原有 ref，输入仍写回同一份向导表单。
export function createExportObjectsStepModel(wizard: UnwrapNestedRefs<ExportWizard>) {
  const fromWizard = <K extends keyof typeof wizard>(key: K) => toRef(wizard, key)
  return reactive({
    validation: {
      fieldPrefix: fromWizard('fieldPrefix'),
      attemptedStep: fromWizard('attemptedStep'),
    },
    scope: {
      exportMode: fromWizard('exportMode'),
      scopeKind: fromWizard('scopeKind'),
      contentKind: fromWizard('contentKind'),
      objectType: fromWizard('objectType'),
    },
    nodeBinding: {
      nodeLoadFailure: fromWizard('nodeLoadFailure'),
      loadingNodes: fromWizard('loadingNodes'),
      onNodeDropdownVisibleChange: fromWizard('onNodeDropdownVisibleChange'),
      loadNodeCandidates: fromWizard('loadNodeCandidates'),
      selectedNodeID: fromWizard('selectedNodeID'),
      derivedDraftBindingLocked: fromWizard('derivedDraftBindingLocked'),
      nodes: fromWizard('nodes'),
      selectedSource: fromWizard('selectedSource'),
    },
    databases: {
      database: fromWizard('database'),
      databaseDropdownOpen: fromWizard('databaseDropdownOpen'),
      databaseCatalogLoading: fromWizard('databaseCatalogLoading'),
      onDatabaseDropdownVisibleChange: fromWizard('onDatabaseDropdownVisibleChange'),
      scheduleDatabaseCatalog: fromWizard('scheduleDatabaseCatalog'),
      selectDatabaseOption: fromWizard('selectDatabaseOption'),
      databaseOptions: fromWizard('databaseOptions'),
      databaseCatalogFailure: fromWizard('databaseCatalogFailure'),
      databaseCatalogLoaded: fromWizard('databaseCatalogLoaded'),
      manualDatabaseInput: fromWizard('manualDatabaseInput'),
      manualDatabaseError: fromWizard('manualDatabaseError'),
      manualDatabaseOpen: fromWizard('manualDatabaseOpen'),
      loadDatabaseCatalog: fromWizard('loadDatabaseCatalog'),
      databaseCatalogTruncated: fromWizard('databaseCatalogTruncated'),
      confirmManualDatabase: fromWizard('confirmManualDatabase'),
    },
    resultSet: {
      querySql: fromWizard('querySql'),
      queryResultLimit: fromWizard('queryResultLimit'),
      objectInputMessage: fromWizard('objectInputMessage'),
      migrateLegacyQuery: fromWizard('migrateLegacyQuery'),
    },
    candidates: {
      candidateTotalCount: fromWizard('candidateTotalCount'),
      candidateObjectKeyword: fromWizard('candidateObjectKeyword'),
      loadCatalog: fromWizard('loadCatalog'),
      catalogLoading: fromWizard('catalogLoading'),
      catalogKeywordTooLong: fromWizard('catalogKeywordTooLong'),
      catalogFailure: fromWizard('catalogFailure'),
      visibleObjectCategories: fromWizard('visibleObjectCategories'),
      candidateGroupExpanded: fromWizard('candidateGroupExpanded'),
      chooseObjectCategory: fromWizard('chooseObjectCategory'),
      selectableCategoryNames: fromWizard('selectableCategoryNames'),
      categorySelectedCount: fromWizard('categorySelectedCount'),
      toggleCategorySelection: fromWizard('toggleCategorySelection'),
      catalogCount: fromWizard('catalogCount'),
      candidateObjectNames: fromWizard('candidateObjectNames'),
      catalogLoaded: fromWizard('catalogLoaded'),
      visibleCandidateObjectNames: fromWizard('visibleCandidateObjectNames'),
      toggleCandidate: fromWizard('toggleCandidate'),
    },
    selected: {
      objectNames: fromWizard('objectNames'),
      enteredObjectCount: fromWizard('enteredObjectCount'),
      allSelectedObjects: fromWizard('allSelectedObjects'),
      clearObjectNameRows: fromWizard('clearObjectNameRows'),
      selectedObjectKeyword: fromWizard('selectedObjectKeyword'),
      visibleSelectedGroups: fromWizard('visibleSelectedGroups'),
      selectedGroupExpanded: fromWizard('selectedGroupExpanded'),
      clearObjectCategory: fromWizard('clearObjectCategory'),
      removeObjectNameRow: fromWizard('removeObjectNameRow'),
    },
    filters: {
      objectAdvancedCount: fromWizard('objectAdvancedCount'),
      sequencePolicy: fromWizard('sequencePolicy'),
      sequencePolicySupported: fromWizard('sequencePolicySupported'),
      dataOptionsActive: fromWizard('dataOptionsActive'),
      excludeTablesSupported: fromWizard('excludeTablesSupported'),
      excludeTablesText: fromWizard('excludeTablesText'),
      includeColumnNames: fromWizard('includeColumnNames'),
      excludeColumnNames: fromWizard('excludeColumnNames'),
      excludeDataTypes: fromWizard('excludeDataTypes'),
      whereSupported: fromWizard('whereSupported'),
      where: fromWizard('where'),
      partitionSupported: fromWizard('partitionSupported'),
      partition: fromWizard('partition'),
    },
  })
}

export type ExportObjectsStepModel = ReturnType<typeof createExportObjectsStepModel>

export type ExportFormatStepModel = Pick<UnwrapNestedRefs<ExportWizard>, 'blockSizeChoices' | 'formatChangeNotice' | 'contentKind' | 'dataOptionsActive' | 'fieldPrefix' | 'formatKind' | 'fileEncoding' | 'ordinaryFormat' | 'draftValidationMessage' | 'columnSeparator' | 'columnSplitter' | 'columnQuote' | 'lineSeparator' | 'columnQuoteMode' | 'nullString' | 'escapeCharacter' | 'weakRead' | 'addExtraMessage' | 'enableHiddenPk' | 'preserveZeroDatetime' | 'extraMessageSupported' | 'hiddenPkSupported' | 'oracleSessionFormatsSupported' | 'timeValueFormat' | 'timestampValueFormat' | 'timestampTzValueFormat' | 'timestampLtzValueFormat' | 'nlsDateFormat' | 'nlsTimestampFormat' | 'nlsTimestampTzFormat' | 'dropObject' | 'retainSchema' | 'compactSchemaSupported' | 'compactSchema' | 'scopeKind' | 'querySql' | 'snapshot' | 'flashbackScn' | 'flashbackTimestamp' | 'tableOnlySelection' | 'excludeVirtualColumns' | 'selectedSource' | 'skipHeader' | 'withTrim' | 'trailDelimiter' | 'removeNewline' | 'noNestedDir' | 'retainEmptyFiles' | 'formatAdvancedCount' | 'timestampFormatsSupported' | 'datetimeValueFormat' | 'dateValueFormat' | 'splitUnit' | 'changeSplitUnit' | 'attemptedStep' | 'blockSize' | 'splitThreshold' | 'compress' | 'compressionAlgo' | 'compressionLevel'>

export type ExportOutputStepModel = Pick<UnwrapNestedRefs<ExportWizard>, 'attemptedStep' | 'selectedNodeID' | 'nodeLoadFailure' | 'loadNodeCandidates' | 'loadingNodes' | 'selectedNode' | 'derivedDraftBindingLocked' | 'nodes' | 'onNodeDropdownVisibleChange' | 'outputKind' | 'storageBucket' | 'storagePath' | 'storageEndpoint' | 'storageRegion' | 'fieldPrefix' | 'storageCredentialLoadFailure' | 'loadStorageCredentials' | 'loadingStorageCredentials' | 'storageCredentialID' | 'matchingStorageCredentials' | 'filePath' | 'outputPathPlaceholder' | 'fieldError' | 'validationAttempt' | 'logPath' | 'skipCheckDir' | 'executionAdvancedCount' | 'dataOptionsActive' | 'maxFileSize' | 'thread' | 'pageSize' | 'parallelMacro' | 'selectedSource' | 'fetchSize' | 'jvmMemory' | 'tmpPath'>

export type ExportReviewStepModel = Pick<UnwrapNestedRefs<ExportWizard>, 'fieldPrefix' | 'activePrecheck' | 'draftDirty' | 'draftLoadFailure' | 'loadCreatedDraft' | 'currentDraft' | 'displayedDraftConfig' | 'storageOutput' | 'precheckWaitingForResults' | 'precheckGroups' | 'precheckOverview' | 'precheckExpired' | 'commandPreview' | 'copyCommand' | 'previewingCommand' | 'commandPreviewFailure' | 'loadCommandPreview' | 'copyFailure' | 'submissionFailure' | 'moveToStep'>

export type ExportSummaryModel = Pick<UnwrapNestedRefs<ExportWizard>, 'titles' | 'activeStep' | 'displayedSource' | 'displayedDraftConfig' | 'draftScopeSummary' | 'draftContentLabel' | 'draftDeliverySummary' | 'draftFileSummary' | 'database' | 'scopeKind' | 'contentKind' | 'formatKind' | 'displayedNode' | 'activePrecheck'>

export type ExportSubmitConfirmationModel = Pick<UnwrapNestedRefs<ExportWizard>, 'submitConfirmationOpen' | 'submitting' | 'submissionUncertain' | 'closeSubmitConfirmation' | 'submitCancelID' | 'confirmSubmitTask' | 'displayedSource' | 'draftScopeSummary' | 'displayedDraftConfig' | 'dropObject' | 'removeNewline' | 'submissionFailure'>
