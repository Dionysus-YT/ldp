package parammeta

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"reflect"
	"testing"
)

const (
	defaultRevisionResource           = "resources/obdumper-4.3.5-slice-v5.json"
	legacyGeneralizedRevisionResource = "resources/obdumper-4.3.5-slice-v6.json"
	generalizedRevisionResource       = "resources/obdumper-4.3.5-slice-v7.json"
	maxInheritanceDepth               = 8
)

//go:embed resources/*.json
var resourceFiles embed.FS

type revisionManifest struct {
	MetadataVersion string `json:"metadataVersion"`
	BaseVersion     string `json:"baseVersion"`
	BaseResource    string `json:"baseResource"`
	BaseSHA256      string `json:"baseSha256"`
	// Inherits 声明先应用的上游修订清单文件名；链式加载从基线逐层叠加。
	Inherits          string `json:"inherits,omitempty"`
	CapabilityVersion string `json:"capabilityVersion,omitempty"`
	// CategoryOrder 与 SourceDocuments 允许泛化清单在继承链末端声明新的分类顺序与证据来源。
	CategoryOrder   []string             `json:"categoryOrder,omitempty"`
	SourceDocuments []string             `json:"sourceDocuments,omitempty"`
	RevisionReason  string               `json:"revisionReason"`
	Overrides       []definitionOverride `json:"overrides"`
	Additions       []Definition         `json:"additions"`
}

type definitionOverride struct {
	DefinitionID     string `json:"definitionId"`
	ExplicitBoolean  bool   `json:"explicitBoolean,omitempty"`
	ShortName        string `json:"shortName,omitempty"`
	EmissionTarget   string `json:"emissionTarget"`
	SecurityProperty string `json:"securityProperty,omitempty"`
	// SupportState 允许泛化修订把已取证参数从 VALIDATION_GATED 提升为 ENABLED；空值表示保持基线状态。
	SupportState string `json:"supportState,omitempty"`
	RequiredWhen *Rule  `json:"requiredWhen,omitempty"`
	// Activation 允许泛化修订扩展参数激活规则（如把 CSV 专属参数扩展为 CSV/CUT 多格式）；空值表示保持基线规则。
	Activation     *Rule    `json:"activation,omitempty"`
	AppendEvidence []string `json:"appendEvidence"`
	// CapabilityVersions 仅在新修订显式设置时替换，保留历史版本能力绑定。
	CapabilityVersions []string `json:"capabilityVersions,omitempty"`
	// DependsOn 仅新修订显式声明时替换依赖，不改变历史目录。
	DependsOn *[]string `json:"dependsOn,omitempty"`
}

// LoadObjectSelection 加载五类对象专用的新增目录，历史 v5～v7 元数据保持不变。
func LoadObjectSelection() (*Catalog, error) {
	return loadFromFS(resourceFiles, "resources/obdumper-4.3.5-slice-v8-object-selection.json")
}
func LoadLegacyGeneralized() (*Catalog, error) {
	return loadFromFS(resourceFiles, legacyGeneralizedRevisionResource)
}

func loadFromFS(files fs.FS, revisionResource string) (*Catalog, error) {
	raw, manifest, err := loadRevisionChain(files, revisionResource, 0)
	if err != nil {
		return nil, err
	}
	raw.MetadataVersion = manifest.MetadataVersion
	// 顶层清单的能力版本是权威值：泛化目录用空值表示多能力子集模式。
	raw.CapabilityVersion = manifest.CapabilityVersion
	if len(manifest.CategoryOrder) != 0 {
		raw.CategoryOrder = append([]string(nil), manifest.CategoryOrder...)
	}
	if len(manifest.SourceDocuments) != 0 {
		raw.SourceDocuments = append([]string(nil), manifest.SourceDocuments...)
	}
	return buildCatalog(raw, manifest.BaseVersion, manifest.RevisionReason)
}

// loadRevisionChain 递归应用继承链：先加载上游修订结果，再叠加当前清单的 overrides/additions。
func loadRevisionChain(files fs.FS, revisionResource string, depth int) (resource, revisionManifest, error) {
	if depth > maxInheritanceDepth {
		return resource{}, revisionManifest{}, errors.New("parameter metadata inheritance chain is too deep")
	}
	manifestContent, err := fs.ReadFile(files, revisionResource)
	if err != nil {
		return resource{}, revisionManifest{}, fmt.Errorf("read parameter metadata revision: %w", err)
	}
	manifest, err := decodeManifest(manifestContent)
	if err != nil {
		return resource{}, revisionManifest{}, err
	}
	var raw resource
	if manifest.Inherits != "" {
		inherited, _, err := loadRevisionChain(files, "resources/"+manifest.Inherits, depth+1)
		if err != nil {
			return resource{}, revisionManifest{}, err
		}
		raw = inherited
	} else {
		baseContent, err := fs.ReadFile(files, "resources/"+manifest.BaseResource)
		if err != nil {
			return resource{}, revisionManifest{}, fmt.Errorf("read parameter metadata base: %w", err)
		}
		digest := sha256.Sum256(baseContent)
		if fmt.Sprintf("%x", digest) != manifest.BaseSHA256 {
			return resource{}, revisionManifest{}, errors.New("parameter metadata base checksum mismatch")
		}
		raw, err = decodeResource(baseContent)
		if err != nil {
			return resource{}, revisionManifest{}, err
		}
		if raw.MetadataVersion != manifest.BaseVersion {
			return resource{}, revisionManifest{}, errors.New("parameter metadata base version mismatch")
		}
		for index := range raw.Definitions {
			raw.Definitions[index].EmissionTarget = "ARGV"
		}
	}
	if err := applyOverrides(&raw, manifest.Overrides); err != nil {
		return resource{}, revisionManifest{}, err
	}
	if err := applyAdditions(&raw, manifest.Additions); err != nil {
		return resource{}, revisionManifest{}, err
	}
	return raw, manifest, nil
}
func decodeResource(content []byte) (resource, error) {
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	var raw resource
	if err := decoder.Decode(&raw); err != nil {
		return resource{}, fmt.Errorf("decode parameter metadata: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return resource{}, errors.New("parameter metadata contains trailing JSON values")
		}
		return resource{}, fmt.Errorf("decode parameter metadata trailer: %w", err)
	}
	return raw, nil
}

func decodeManifest(content []byte) (revisionManifest, error) {
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	var manifest revisionManifest
	if err := decoder.Decode(&manifest); err != nil {
		return revisionManifest{}, fmt.Errorf("decode parameter metadata revision: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return revisionManifest{}, errors.New("parameter metadata revision contains trailing JSON values")
	}
	if manifest.BaseVersion != "obdumper-4.3.5-slice-v1" || manifest.BaseResource != "obdumper-4.3.5-slice-v1.json" || len(manifest.BaseSHA256) != 64 || manifest.RevisionReason == "" {
		return revisionManifest{}, errors.New("parameter metadata revision base is invalid")
	}
	switch manifest.MetadataVersion {
	case currentMetadataVersion:
		// v5 是冻结的单表 CSV 基线：固定 4 overrides + 2 additions，能力版本必填。
		if manifest.Inherits != "" || manifest.CapabilityVersion != "export-odp-single-table-csv-v1" || len(manifest.CategoryOrder) != 0 || len(manifest.SourceDocuments) != 0 {
			return revisionManifest{}, errors.New("parameter metadata revision identity is unsupported")
		}
		if len(manifest.Overrides) != 4 || len(manifest.Additions) != 2 {
			return revisionManifest{}, errors.New("parameter metadata revision content is invalid")
		}
	case legacyGeneralizedMetadataVersion:
		// v6 是 v7 继承链的中间层（EX-I7 第一批 2026-08-11）：继承 v5，additions 41、overrides 10。
		if manifest.Inherits != "obdumper-4.3.5-slice-v5.json" || manifest.CapabilityVersion != "" {
			return revisionManifest{}, errors.New("parameter metadata revision identity is unsupported")
		}
		if len(manifest.CategoryOrder) == 0 || len(manifest.SourceDocuments) == 0 || len(manifest.Overrides) != 10 || len(manifest.Additions) != 41 {
			return revisionManifest{}, errors.New("parameter metadata revision content is invalid")
		}
	case generalizedMetadataVersion:
		// v7 是泛化能力的已取证子集：必须继承 v6，不固定单一能力版本。
		// 第二批（2026-08-13 受控实测）新增时间戳值格式 9 个、--partition/--exclude-data-types/
		// --enable-hidden-pk 与 --add-extra-message，additions 由 41 增至 54；
		// 1 项 override 撤销 v6 对 --table 的错误 shortName（-t 是 --tenant 的短选项）。
		if manifest.Inherits != "obdumper-4.3.5-slice-v6.json" || manifest.CapabilityVersion != "" {
			return revisionManifest{}, errors.New("parameter metadata revision identity is unsupported")
		}
		if len(manifest.CategoryOrder) == 0 || len(manifest.SourceDocuments) == 0 || len(manifest.Overrides) != 1 || len(manifest.Additions) != 13 {
			return revisionManifest{}, errors.New("parameter metadata revision content is invalid")
		}
	case objectSelectionMetadataVersion:
		if manifest.Inherits != "obdumper-4.3.5-slice-v7.json" || manifest.CapabilityVersion != "" || len(manifest.CategoryOrder) == 0 || len(manifest.SourceDocuments) == 0 || len(manifest.Overrides) != 0 || len(manifest.Additions) != 3 {
			return revisionManifest{}, errors.New("parameter metadata object selection revision is invalid")
		}
	case combinedObjectMetadataVersion:
		if manifest.Inherits != "obdumper-4.3.5-slice-v8-object-selection.json" || manifest.CapabilityVersion != "" || len(manifest.CategoryOrder) == 0 || len(manifest.SourceDocuments) == 0 || len(manifest.Overrides) != 4 || len(manifest.Additions) != 0 {
			return revisionManifest{}, errors.New("parameter metadata combined object selection revision is invalid")
		}
	case ddlTextFormatsMetadataVersion:
		if manifest.Inherits != "obdumper-4.3.5-slice-v9-combined-object-selection.json" || manifest.CapabilityVersion != "" || len(manifest.CategoryOrder) == 0 || len(manifest.SourceDocuments) == 0 || len(manifest.Overrides) != 52 || len(manifest.Additions) != 0 {
			return revisionManifest{}, errors.New("parameter metadata ddl text format revision is invalid")
		}
	case expertParametersMetadataVersion:
		if manifest.Inherits != "obdumper-4.3.5-slice-v10-ddl-text-formats.json" || manifest.CapabilityVersion != "" || len(manifest.CategoryOrder) == 0 || len(manifest.SourceDocuments) == 0 || len(manifest.Overrides) != 13 || len(manifest.Additions) != 4 {
			return revisionManifest{}, errors.New("parameter metadata expert parameters revision is invalid")
		}
	case schemaBooleanMetadataVersion:
		if manifest.Inherits != "obdumper-4.3.5-slice-v11-expert-parameters.json" || manifest.CapabilityVersion != "" || len(manifest.Overrides) != 1 || len(manifest.Additions) != 0 || len(manifest.SourceDocuments) == 0 {
			return revisionManifest{}, errors.New("parameter metadata schema boolean revision is invalid")
		}
	case oracleObjectsMetadataVersion:
		if manifest.Inherits != "obdumper-4.3.5-slice-v12-schema-boolean.json" || manifest.CapabilityVersion != "" || len(manifest.Overrides) != 0 || len(manifest.Additions) != 5 || len(manifest.SourceDocuments) == 0 || len(manifest.CategoryOrder) == 0 {
			return revisionManifest{}, errors.New("parameter metadata oracle objects revision is invalid")
		}
	default:
		return revisionManifest{}, errors.New("parameter metadata revision identity is unsupported")
	}
	return manifest, nil
}

// applyAdditions 将当前版本确认新增的参数定义附加到不可变基础元数据。
// 仅允许清单声明的受控定义进入目录，避免调用方以自由字段绕过参数校验。
func applyAdditions(raw *resource, additions []Definition) error {
	if raw == nil {
		return errors.New("parameter metadata additions are invalid")
	}
	raw.Definitions = append(raw.Definitions, additions...)
	return nil
}

func applyOverrides(raw *resource, overrides []definitionOverride) error {
	byID := make(map[string]int, len(raw.Definitions))
	for index, definition := range raw.Definitions {
		byID[definition.DefinitionID] = index
	}
	seen := make(map[string]struct{}, len(overrides))
	for _, override := range overrides {
		if _, duplicate := seen[override.DefinitionID]; duplicate {
			return fmt.Errorf("duplicate parameter metadata override %q", override.DefinitionID)
		}
		seen[override.DefinitionID] = struct{}{}
		index, ok := byID[override.DefinitionID]
		if !ok {
			return fmt.Errorf("parameter metadata override %q is unknown", override.DefinitionID)
		}
		raw.Definitions[index].EmissionTarget = override.EmissionTarget
		raw.Definitions[index].SecurityProperty = override.SecurityProperty
		raw.Definitions[index].ShortName = override.ShortName
		if override.ExplicitBoolean {
			raw.Definitions[index].ExplicitBoolean = true
		}
		if override.SupportState != "" {
			if !oneOf(override.SupportState, "ENABLED", "VALIDATION_GATED") {
				return fmt.Errorf("parameter metadata override %q has unsupported support state", override.DefinitionID)
			}
			raw.Definitions[index].SupportState = override.SupportState
		}
		if override.RequiredWhen != nil {
			raw.Definitions[index].RequiredWhen = *override.RequiredWhen
		}
		if override.Activation != nil {
			raw.Definitions[index].Activation = *override.Activation
		}
		if override.CapabilityVersions != nil {
			raw.Definitions[index].CapabilityVersions = append([]string(nil), override.CapabilityVersions...)
		}
		if override.DependsOn != nil {
			raw.Definitions[index].DependsOn = append([]string(nil), (*override.DependsOn)...)
		}
		raw.Definitions[index].OfficialEvidence = append(raw.Definitions[index].OfficialEvidence, override.AppendEvidence...)
	}
	return nil
}

// 按重构前加载链逐个核对全部字段、次序、能力版本和来源标识。
func Test现役目录与原规则完全一致(t *testing.T) {
	for _, entry := range ExportCatalogs() {
		got, err := entry.Load()
		if err != nil {
			t.Fatal(err)
		}
		want, err := loadFromFS(resourceFiles, "resources/"+got.MetadataVersion()+".json")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatal("目录变化", got.MetadataVersion(), err)
		}
	}
	for _, name := range []string{legacyGeneralizedMetadataVersion, objectSelectionMetadataVersion, ""} {
		if _, err := activeCatalog(name); err == nil {
			t.Fatal("非现役目录可用")
		}
	}
}
