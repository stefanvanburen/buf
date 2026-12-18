// Copyright 2020-2026 Buf Technologies, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// This file implements tracking and code lens support for buf.yaml files.

package buflsp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"buf.build/go/standard/xlog/xslog"
	"github.com/bufbuild/buf/private/buf/bufworkspace"
	"github.com/bufbuild/buf/private/bufpkg/bufconfig"
	"github.com/bufbuild/buf/private/bufpkg/bufmodule"
	"github.com/bufbuild/buf/private/bufpkg/bufparse"
	"github.com/bufbuild/buf/private/pkg/normalpath"
	"github.com/bufbuild/buf/private/pkg/uuidutil"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
	"go.yaml.in/yaml/v3"
)

const (
	// commandUpdateAllDeps is the LSP workspace command to update all dependencies
	// in the buf.yaml file to their latest versions.
	commandUpdateAllDeps = "buf.dep.updateAll"
	// commandCheckUpdates is the LSP workspace command to check whether newer
	// versions of dependencies are available and publish informational diagnostics
	// for any that are outdated. It does not modify any files.
	commandCheckUpdates = "buf.dep.checkUpdates"
	// "deps" is the deps: key in buf.yaml.
	//
	// Ref: https://buf.build/docs/configuration/v2/buf-yaml/#deps
	bufYAMLDepsKey = "deps"
	// bufYAMLCheckTimeout is the deadline for background buf.yaml validation goroutines.
	bufYAMLCheckTimeout = 30 * time.Second
)

// bufYAMLIgnorePath is a single entry from a lint.ignore or breaking.ignore sequence
// in buf.yaml, together with its source position for diagnostic reporting.
type bufYAMLIgnorePath struct {
	path      string         // raw value as written in buf.yaml
	pathRange protocol.Range // position of the value node
}

// bufYAMLManager tracks open buf.yaml files in the LSP session.
type bufYAMLManager struct {
	lsp *lsp

	// mu guards uriToFile and uriToCancel.
	mu          sync.Mutex
	uriToFile   map[uri.URI]*bufYAMLFile
	uriToCancel map[uri.URI]context.CancelFunc // cancel funcs for in-flight CheckWorkspace goroutines
}

func newBufYAMLManager(lsp *lsp) *bufYAMLManager {
	return &bufYAMLManager{
		lsp:         lsp,
		uriToFile:   make(map[uri.URI]*bufYAMLFile),
		uriToCancel: make(map[uri.URI]context.CancelFunc),
	}
}

// bufYAMLFile holds the parsed state of an open buf.yaml file.
type bufYAMLFile struct {
	text                string // raw file content, used for completion
	depsKeyLine         uint32 // 0-indexed line of the "deps:" key
	deps                []bufYAMLDep
	docNode             *yaml.Node          // parsed YAML document node, nil if parse failed
	lintIgnorePaths     []bufYAMLIgnorePath // entries from lint.ignore
	breakingIgnorePaths []bufYAMLIgnorePath // entries from breaking.ignore

	// Diagnostics from different sources, merged when publishing.
	// All four fields are guarded by bufYAMLManager.mu.
	depDiagnostics        []protocol.Diagnostic
	ignoreDiagnostics     []protocol.Diagnostic
	unusedDepDiagnostics  []protocol.Diagnostic
	missingDepDiagnostics []protocol.Diagnostic
}

// bufYAMLDep is a single entry in the deps sequence with its source position.
type bufYAMLDep struct {
	// ref is the dep string, e.g. "buf.build/googleapis/googleapis".
	ref string
	// depRange is the range spanning the dep string value in the file.
	depRange protocol.Range
	// inBlockSequence reports whether the dep is an entry of a block sequence
	// ("- ref" on its own line), which a quick fix can remove by deleting its line.
	inBlockSequence bool
}

// isBufYAMLURI reports whether uri refers to a buf.yaml file.
func isBufYAMLURI(fileURI uri.URI) bool {
	return fileURIBase(fileURI) == bufconfig.DefaultBufYAMLFileName
}

// Track opens or refreshes a buf.yaml file.
func (m *bufYAMLManager) Track(fileURI uri.URI, text string) {
	normalized := normalizeURI(fileURI)
	f := &bufYAMLFile{text: text}
	f.depsKeyLine, f.deps, f.docNode, _ = parseBufYAMLDeps([]byte(text))
	if f.docNode != nil {
		f.lintIgnorePaths, f.breakingIgnorePaths = parseBufYAMLIgnorePathsFromDoc(f.docNode)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if cancel, ok := m.uriToCancel[normalized]; ok {
		cancel()
		delete(m.uriToCancel, normalized)
	}
	m.uriToFile[normalized] = f
}

// Close stops tracking a buf.yaml file and clears any diagnostics it published.
func (m *bufYAMLManager) Close(ctx context.Context, fileURI uri.URI) {
	normalized := normalizeURI(fileURI)
	m.mu.Lock()
	if cancel, ok := m.uriToCancel[normalized]; ok {
		cancel()
		delete(m.uriToCancel, normalized)
	}
	delete(m.uriToFile, normalized)
	m.mu.Unlock()
	publishDiagnostics(ctx, m.lsp.client, normalized, nil)
}

// GetCodeLenses returns code lenses for the given buf.yaml URI.
// Returns nil if no deps are declared.
//
// Two whole-file lenses are shown at the deps: key line:
//   - "Update all dependencies" triggers buf.dep.updateAll
//   - "Check for updates" triggers buf.dep.checkUpdates
func (m *bufYAMLManager) GetCodeLenses(fileURI uri.URI) []protocol.CodeLens {
	m.mu.Lock()
	f, ok := m.uriToFile[normalizeURI(fileURI)]
	m.mu.Unlock()
	if !ok || len(f.deps) == 0 {
		return nil
	}
	keyLine := f.depsKeyLine
	keyRange := protocol.Range{
		Start: protocol.Position{Line: keyLine, Character: 0},
		End:   protocol.Position{Line: keyLine, Character: 0},
	}
	return []protocol.CodeLens{
		{
			Range: keyRange,
			Command: protocol.Command{
				Title:     "Update all dependencies",
				Command:   commandUpdateAllDeps,
				Arguments: []protocol.LSPAny{newStringLSPAny(string(fileURI))},
			},
		},
		{
			Range: keyRange,
			Command: protocol.Command{
				Title:     "Check for updates",
				Command:   commandCheckUpdates,
				Arguments: []protocol.LSPAny{newStringLSPAny(string(fileURI))},
			},
		},
	}
}

// ExecuteUpdateAll runs buf dep update for all configured deps in the
// workspace containing the given buf.yaml URI, then checks the buf.yaml
// against the updated buf.lock.
func (m *bufYAMLManager) ExecuteUpdateAll(ctx context.Context, fileURI uri.URI) error {
	dirPath := filepath.Dir(fileURI.FsPath())
	if err := updateDeps(ctx, m.lsp, dirPath); err != nil {
		return err
	}
	// The workspace check reads buf.lock, which the update changed.
	m.CheckWorkspace(fileURI)
	return nil
}

// ExecuteCheckUpdates queries the BSR for the latest commit of each configured
// dependency and publishes an informational diagnostic on any dep line where a
// newer version is available. It does not modify any files.
func (m *bufYAMLManager) ExecuteCheckUpdates(ctx context.Context, fileURI uri.URI) error {
	normalized := normalizeURI(fileURI)
	m.mu.Lock()
	f, ok := m.uriToFile[normalized]
	m.mu.Unlock()
	if !ok {
		return nil
	}

	dirPath := filepath.Dir(fileURI.FsPath())
	workspaceDepManager, err := m.lsp.controller.GetWorkspaceDepManager(ctx, dirPath)
	if err != nil {
		return fmt.Errorf("getting workspace dep manager: %w", err)
	}

	configuredRefs, err := workspaceDepManager.ConfiguredDepModuleRefs(ctx)
	if err != nil {
		return fmt.Errorf("getting configured dep module refs: %w", err)
	}
	if len(configuredRefs) == 0 {
		publishDiagnostics(ctx, m.lsp.client, normalized, nil)
		return nil
	}

	// Build a map from full name → current pinned commit (from buf.lock).
	currentKeys, err := workspaceDepManager.ExistingBufLockFileDepModuleKeys(ctx)
	if err != nil {
		return fmt.Errorf("getting existing buf.lock deps: %w", err)
	}
	currentByFullName, err := bufparse.FullNameStringToUniqueValue(currentKeys)
	if err != nil {
		return fmt.Errorf("duplicate module keys in buf.lock: %w", err)
	}

	// Build a map from full name → YAML position for each dep entry.
	depPosByFullName := make(map[string]protocol.Range, len(f.deps))
	for _, dep := range f.deps {
		ref, err := bufparse.ParseRef(dep.ref)
		if err != nil {
			continue
		}
		depPosByFullName[ref.FullName().String()] = dep.depRange
	}

	latestKeys, err := m.lsp.moduleKeyProvider.GetModuleKeysForModuleRefs(
		ctx,
		configuredRefs,
		workspaceDepManager.BufLockFileDigestType(),
	)
	if err != nil {
		return fmt.Errorf("resolving latest module versions: %w", err)
	}

	// Emit an informational diagnostic for every dep whose latest commit differs
	// from the currently pinned commit.
	var depDiagnostics []protocol.Diagnostic
	for _, latestKey := range latestKeys {
		fullName := latestKey.FullName().String()
		currentKey, pinned := currentByFullName[fullName]
		if !pinned {
			// Not yet pinned in buf.lock; skip.
			continue
		}
		if latestKey.CommitID() == currentKey.CommitID() {
			continue
		}
		depRange, ok := depPosByFullName[fullName]
		if !ok {
			continue
		}
		depDiagnostics = append(depDiagnostics, protocol.Diagnostic{
			Range:    depRange,
			Severity: protocol.DiagnosticSeverityInformation,
			Source:   protocol.NewOptional(serverName),
			Message: protocol.String(fmt.Sprintf(
				"%s can be updated to %s",
				fullName,
				uuidutil.ToDashless(latestKey.CommitID()),
			)),
		})
	}
	m.mu.Lock()
	if f, ok := m.uriToFile[normalized]; ok {
		f.depDiagnostics = depDiagnostics
	}
	m.mu.Unlock()
	m.publishAllDiagnostics(ctx, normalized)
	return nil
}

// CheckWorkspace asynchronously checks the given buf.yaml against its
// workspace. It publishes a warning diagnostic for each lint.ignore or
// breaking.ignore path that does not match any file, and for each dep that no
// file in the workspace uses, directly or through another dep.
func (m *bufYAMLManager) CheckWorkspace(fileURI uri.URI) {
	normalized := normalizeURI(fileURI)
	m.mu.Lock()
	f, ok := m.uriToFile[normalized]
	if !ok || (len(f.lintIgnorePaths) == 0 && len(f.breakingIgnorePaths) == 0 && len(f.deps) == 0) {
		m.mu.Unlock()
		return
	}
	if cancel, ok := m.uriToCancel[normalized]; ok {
		cancel()
	}
	lintIgnorePaths := f.lintIgnorePaths
	breakingIgnorePaths := f.breakingIgnorePaths
	deps := f.deps
	ctx, cancel := context.WithTimeout(m.lsp.connCtx, bufYAMLCheckTimeout)
	m.uriToCancel[normalized] = cancel
	m.mu.Unlock()
	go func() {
		defer cancel()
		if err := m.runWorkspaceChecks(ctx, normalized, lintIgnorePaths, breakingIgnorePaths, deps); err != nil {
			m.lsp.logger.WarnContext(ctx, "buf.yaml: workspace check failed",
				slog.String("uri", string(normalized)),
				xslog.ErrorAttr(err),
			)
		}
	}()
}

// runWorkspaceChecks is the synchronous body of CheckWorkspace.
func (m *bufYAMLManager) runWorkspaceChecks(
	ctx context.Context,
	fileURI uri.URI,
	lintIgnorePaths, breakingIgnorePaths []bufYAMLIgnorePath,
	deps []bufYAMLDep,
) error {
	dirPath := filepath.Dir(fileURI.FsPath())
	bufWorkspace, err := m.lsp.controller.GetWorkspace(ctx, dirPath)
	if err != nil {
		var missingErr *bufworkspace.DepsMissingFromLockError
		if !errors.As(err, &missingErr) {
			return fmt.Errorf("getting workspace: %w", err)
		}
		m.mu.Lock()
		// The workspace did not load, so nothing can be said about the other checks.
		if f, ok := m.uriToFile[fileURI]; ok {
			f.ignoreDiagnostics = nil
			f.unusedDepDiagnostics = nil
			f.missingDepDiagnostics = bufYAMLMissingDepDiagnostics(deps, missingErr.ModuleFullNames)
		}
		m.mu.Unlock()
		m.publishAllDiagnostics(ctx, fileURI)
		return nil
	}

	// Collect workspace-relative paths of all proto files in target modules.
	workspaceFileSet := make(map[string]struct{})
	for _, module := range bufWorkspace.Modules() {
		if !module.IsTarget() {
			continue
		}
		if err := module.WalkFileInfos(ctx, func(fileInfo bufmodule.FileInfo) error {
			if fileInfo.FileType() != bufmodule.FileTypeProto {
				return nil
			}
			localPath := fileInfo.LocalPath()
			if localPath == "" {
				return nil
			}
			normalizedRelPath, err := normalpath.Rel(dirPath, localPath)
			if err != nil {
				return err
			}
			workspaceFileSet[normalizedRelPath] = struct{}{}
			return nil
		}); err != nil {
			return fmt.Errorf("walking module files: %w", err)
		}
	}

	var ignoreDiagnostics []protocol.Diagnostic
	checkIgnorePaths := func(ignorePaths []bufYAMLIgnorePath) {
		for _, ignorePath := range ignorePaths {
			normalizedPath, err := normalpath.NormalizeAndValidate(ignorePath.path)
			if err != nil {
				// Invalid path syntax — already an error in buf lint; skip.
				continue
			}
			matched := false
			for workspaceFilePath := range workspaceFileSet {
				if normalpath.EqualsOrContainsPath(normalizedPath, workspaceFilePath, normalpath.Relative) {
					matched = true
					break
				}
			}
			if !matched {
				ignoreDiagnostics = append(ignoreDiagnostics, protocol.Diagnostic{
					Range:    ignorePath.pathRange,
					Severity: protocol.DiagnosticSeverityWarning,
					Source:   protocol.NewOptional(serverName),
					Message:  protocol.String(fmt.Sprintf("%q does not match any file in the workspace", ignorePath.path)),
				})
			}
		}
	}
	checkIgnorePaths(lintIgnorePaths)
	checkIgnorePaths(breakingIgnorePaths)

	unusedDepDiagnostics, unusedErr := bufYAMLUnusedDepDiagnostics(bufWorkspace, deps)

	m.mu.Lock()
	if f, ok := m.uriToFile[fileURI]; ok {
		f.ignoreDiagnostics = ignoreDiagnostics
		f.unusedDepDiagnostics = unusedDepDiagnostics
		f.missingDepDiagnostics = nil
	}
	m.mu.Unlock()
	m.publishAllDiagnostics(ctx, fileURI)
	return unusedErr
}

// bufYAMLUnusedDepDiagnostics returns a diagnostic for each of deps that no
// module in the workspace uses, as `buf dep prune` reports them.
func bufYAMLUnusedDepDiagnostics(bufWorkspace bufworkspace.Workspace, deps []bufYAMLDep) ([]protocol.Diagnostic, error) {
	if len(deps) == 0 {
		return nil, nil
	}
	malformedDeps, err := bufworkspace.MalformedDepsForWorkspace(bufWorkspace)
	if err != nil {
		return nil, fmt.Errorf("finding unused deps: %w", err)
	}
	unusedFullNames := make(map[string]struct{}, len(malformedDeps))
	for _, malformedDep := range malformedDeps {
		if malformedDep.Type() == bufworkspace.MalformedDepTypeUnused {
			unusedFullNames[malformedDep.ModuleRef().FullName().String()] = struct{}{}
		}
	}
	var diagnostics []protocol.Diagnostic
	for _, dep := range deps {
		ref, err := bufparse.ParseRef(dep.ref)
		if err != nil {
			continue
		}
		if _, unused := unusedFullNames[ref.FullName().String()]; !unused {
			continue
		}
		diagnostics = append(diagnostics, protocol.Diagnostic{
			Range:    dep.depRange,
			Severity: protocol.DiagnosticSeverityWarning,
			Source:   protocol.NewOptional(serverName),
			Message:  protocol.String(fmt.Sprintf("%s is declared in deps but is unused", ref.FullName())),
			Tags:     protocol.NewDiagnosticTags(protocol.DiagnosticTagUnnecessary),
		})
	}
	return diagnostics, nil
}

// bufYAMLMissingDepDiagnostics returns an error diagnostic for each of deps
// whose module full name is in missingFullNames, the deps that buf.lock has no
// entry for.
func bufYAMLMissingDepDiagnostics(deps []bufYAMLDep, missingFullNames []string) []protocol.Diagnostic {
	var diagnostics []protocol.Diagnostic
	for _, dep := range deps {
		ref, err := bufparse.ParseRef(dep.ref)
		if err != nil || !slices.Contains(missingFullNames, ref.FullName().String()) {
			continue
		}
		diagnostics = append(diagnostics, protocol.Diagnostic{
			Range:    dep.depRange,
			Severity: protocol.DiagnosticSeverityError,
			Source:   protocol.NewOptional(serverName),
			Message:  protocol.String(fmt.Sprintf(`%s is declared in deps but not present in buf.lock; run "buf dep update" to update the lock file`, ref.FullName())),
		})
	}
	return diagnostics
}

// publishAllDiagnostics merges dep update, ignore path, unused dep and missing
// dep diagnostics and publishes them.
func (m *bufYAMLManager) publishAllDiagnostics(ctx context.Context, fileURI uri.URI) {
	m.mu.Lock()
	f, ok := m.uriToFile[fileURI]
	if !ok {
		m.mu.Unlock()
		publishDiagnostics(ctx, m.lsp.client, fileURI, nil)
		return
	}
	all := make([]protocol.Diagnostic, 0, len(f.depDiagnostics)+len(f.ignoreDiagnostics)+len(f.unusedDepDiagnostics)+len(f.missingDepDiagnostics))
	all = append(all, f.depDiagnostics...)
	all = append(all, f.ignoreDiagnostics...)
	all = append(all, f.unusedDepDiagnostics...)
	all = append(all, f.missingDepDiagnostics...)
	m.mu.Unlock()
	publishDiagnostics(ctx, m.lsp.client, fileURI, all)
}

// publishDiagnostics publishes diagnostics to the client, clearing any
// previously published diagnostics for uri when passed nil.
func publishDiagnostics(ctx context.Context, client protocol.Client, fileURI uri.URI, diagnostics []protocol.Diagnostic) {
	if diagnostics == nil {
		diagnostics = []protocol.Diagnostic{}
	}
	_ = client.PublishDiagnostics(ctx, &protocol.PublishDiagnosticsParams{
		URI:         fileURI,
		Diagnostics: diagnostics,
	})
}

// parseBufYAMLIgnorePathsFromDoc extracts lint.ignore and breaking.ignore paths
// with their YAML source positions from a parsed buf.yaml document node.
func parseBufYAMLIgnorePathsFromDoc(docNode *yaml.Node) (lintIgnorePaths, breakingIgnorePaths []bufYAMLIgnorePath) {
	if docNode.Kind != yaml.DocumentNode || len(docNode.Content) == 0 {
		return nil, nil
	}
	mapping := docNode.Content[0]
	if mapping.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key := mapping.Content[i]
		val := mapping.Content[i+1]
		switch key.Value {
		case "lint":
			lintIgnorePaths = parseSectionIgnorePaths(val)
		case "breaking":
			breakingIgnorePaths = parseSectionIgnorePaths(val)
		}
	}
	return lintIgnorePaths, breakingIgnorePaths
}

// parseSectionIgnorePaths extracts ignore paths from a lint or breaking section mapping node.
func parseSectionIgnorePaths(sectionNode *yaml.Node) []bufYAMLIgnorePath {
	if sectionNode == nil || sectionNode.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(sectionNode.Content); i += 2 {
		key := sectionNode.Content[i]
		if key.Value != "ignore" {
			continue
		}
		// YAML forbids duplicate keys; stop at the first ignore: key, matching buf's own behavior.
		seq := sectionNode.Content[i+1]
		if seq.Kind != yaml.SequenceNode {
			return nil
		}
		ignorePaths := make([]bufYAMLIgnorePath, 0, len(seq.Content))
		for _, item := range seq.Content {
			if item.Kind != yaml.ScalarNode {
				continue
			}
			ignorePaths = append(ignorePaths, bufYAMLIgnorePath{
				path:      item.Value,
				pathRange: yamlNodeRange(item),
			})
		}
		return ignorePaths
	}
	return nil
}

// updateDeps resolves all configured deps in buf.yaml to their latest commits
// (including transitive dependencies) and writes the updated buf.lock file.
func updateDeps(ctx context.Context, l *lsp, dirPath string) error {
	workspaceDepManager, err := l.controller.GetWorkspaceDepManager(ctx, dirPath)
	if err != nil {
		return fmt.Errorf("getting workspace dep manager: %w", err)
	}
	refs, err := workspaceDepManager.ConfiguredDepModuleRefs(ctx)
	if err != nil {
		return fmt.Errorf("getting configured dep module refs: %w", err)
	}
	if len(refs) == 0 {
		return nil
	}
	moduleKeys, err := l.moduleKeyProvider.GetModuleKeysForModuleRefs(
		ctx,
		refs,
		workspaceDepManager.BufLockFileDigestType(),
	)
	if err != nil {
		return fmt.Errorf("resolving module refs: %w", err)
	}
	allModuleKeys, err := moduleKeysWithTransitiveDeps(ctx, l, moduleKeys)
	if err != nil {
		return fmt.Errorf("resolving transitive deps: %w", err)
	}
	existingPluginKeys, err := workspaceDepManager.ExistingBufLockFileRemotePluginKeys(ctx)
	if err != nil {
		return err
	}
	existingPolicyKeys, err := workspaceDepManager.ExistingBufLockFileRemotePolicyKeys(ctx)
	if err != nil {
		return err
	}
	existingPolicyPluginKeys, err := workspaceDepManager.ExistingBufLockFilePolicyNameToRemotePluginKeys(ctx)
	if err != nil {
		return err
	}
	return workspaceDepManager.UpdateBufLockFile(
		ctx,
		allModuleKeys,
		existingPluginKeys,
		existingPolicyKeys,
		existingPolicyPluginKeys,
	)
}

// moduleKeysWithTransitiveDeps returns the given module keys plus all their
// transitive dependencies, using the BSR graph API.
func moduleKeysWithTransitiveDeps(
	ctx context.Context,
	l *lsp,
	moduleKeys []bufmodule.ModuleKey,
) ([]bufmodule.ModuleKey, error) {
	graph, err := l.graphProvider.GetGraphForModuleKeys(ctx, moduleKeys)
	if err != nil {
		return nil, err
	}
	var all []bufmodule.ModuleKey
	if err := graph.WalkNodes(
		func(key bufmodule.ModuleKey, _ []bufmodule.ModuleKey, _ []bufmodule.ModuleKey) error {
			all = append(all, key)
			return nil
		},
	); err != nil {
		return nil, err
	}
	return all, nil
}

// GetCodeActions returns a quick fix for each diagnostic on a dep that overlaps
// actionRange. For a dep missing from buf.lock, the quick fix runs the
// update-all command, as `buf dep update` does. For an unused dep that is an
// entry of a block sequence, the quick fix deletes the dep's line from
// buf.yaml, and leaves buf.lock to `buf dep prune`, which removes the deps
// that nothing uses, transitive ones included.
func (m *bufYAMLManager) GetCodeActions(fileURI uri.URI, actionRange protocol.Range) []protocol.CommandOrCodeAction {
	normalized := normalizeURI(fileURI)
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.uriToFile[normalized]
	if !ok {
		return nil
	}
	var actions []protocol.CommandOrCodeAction
	for _, diagnostic := range f.missingDepDiagnostics {
		if !rangesOverlap(diagnostic.Range, actionRange) {
			continue
		}
		actions = append(actions, &protocol.CodeAction{
			Title:       "Run buf dep update",
			Kind:        new(protocol.CodeActionKindQuickFix),
			Diagnostics: []protocol.Diagnostic{diagnostic},
			IsPreferred: new(true),
			Command: protocol.Command{
				Title:     "Run buf dep update",
				Command:   commandUpdateAllDeps,
				Arguments: []protocol.LSPAny{newStringLSPAny(string(fileURI))},
			},
		})
	}
	for _, diagnostic := range f.unusedDepDiagnostics {
		if !rangesOverlap(diagnostic.Range, actionRange) {
			continue
		}
		for _, dep := range f.deps {
			if dep.depRange != diagnostic.Range || !dep.inBlockSequence {
				continue
			}
			line := dep.depRange.Start.Line
			actions = append(actions, &protocol.CodeAction{
				Title:       fmt.Sprintf("Remove unused dep %s", dep.ref),
				Kind:        new(protocol.CodeActionKindQuickFix),
				Diagnostics: []protocol.Diagnostic{diagnostic},
				IsPreferred: new(true),
				Edit: &protocol.WorkspaceEdit{
					Changes: map[uri.URI][]protocol.TextEdit{
						fileURI: {{
							Range: protocol.Range{
								Start: protocol.Position{Line: line},
								End:   protocol.Position{Line: line + 1},
							},
						}},
					},
				},
			})
		}
	}
	return actions
}

// GetDocumentLinks returns document links for all dep entries in the buf.yaml
// file. If the dep has an explicit ref (e.g. "buf.build/acme/mod:v1.2.3"),
// the link points to that specific label or commit on BSR. Otherwise it
// points to the module root.
func (m *bufYAMLManager) GetDocumentLinks(fileURI uri.URI) []protocol.DocumentLink {
	m.mu.Lock()
	f, ok := m.uriToFile[normalizeURI(fileURI)]
	m.mu.Unlock()
	if !ok {
		return nil
	}
	links := make([]protocol.DocumentLink, 0, len(f.deps))
	for _, dep := range f.deps {
		ref, err := bufparse.ParseRef(dep.ref)
		if err != nil {
			continue
		}
		links = append(links, protocol.DocumentLink{
			Range:  dep.depRange,
			Target: new(uri.URI(bsrRefDocURL(ref))),
		})
	}
	return links
}

// GetCompletion returns completion items for the buf.yaml field or value at
// the given cursor position, or nil if no completions apply.
func (m *bufYAMLManager) GetCompletion(fileURI uri.URI, pos protocol.Position) []protocol.CompletionItem {
	m.mu.Lock()
	f, ok := m.uriToFile[normalizeURI(fileURI)]
	m.mu.Unlock()
	if !ok {
		return nil
	}
	return getBufYAMLCompletionItems(f.docNode, f.text, pos, filepath.Dir(fileURI.FsPath()))
}

// GetHover returns hover documentation for the buf.yaml field or rule at the
// given position, or nil if the position does not correspond to a known element.
func (m *bufYAMLManager) GetHover(fileURI uri.URI, pos protocol.Position) *protocol.Hover {
	m.mu.Lock()
	f, ok := m.uriToFile[normalizeURI(fileURI)]
	m.mu.Unlock()
	if !ok || f.docNode == nil {
		return nil
	}
	return bufYAMLHover(f.docNode, pos)
}

// parseBufYAMLDeps parses the top-level deps sequence from buf.yaml content.
// It returns the 0-indexed line of the "deps:" key, the dep entries with their
// source positions, the parsed YAML document node for further traversal, and
// any parse error.
//
// Both v1/v1beta1 and v2 buf.yaml formats are supported, as both have a
// top-level deps key containing a sequence of module reference strings.
func parseBufYAMLDeps(content []byte) (depsKeyLine uint32, deps []bufYAMLDep, docNode *yaml.Node, _ error) {
	var doc yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(content)).Decode(&doc); err != nil {
		return 0, nil, nil, err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return 0, nil, &doc, nil
	}
	mapping := doc.Content[0]
	if mapping.Kind != yaml.MappingNode {
		return 0, nil, &doc, nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		keyNode := mapping.Content[i]
		if keyNode.Value != bufYAMLDepsKey {
			continue
		}
		// yaml.v3 uses 1-indexed line/column; LSP uses 0-indexed.
		depsKeyLine = uint32(keyNode.Line - 1)
		seqNode := mapping.Content[i+1]
		if seqNode.Kind != yaml.SequenceNode {
			return depsKeyLine, nil, &doc, nil
		}
		inBlockSequence := seqNode.Style&yaml.FlowStyle == 0
		deps = make([]bufYAMLDep, 0, len(seqNode.Content))
		for _, node := range seqNode.Content {
			if node.Kind != yaml.ScalarNode {
				continue
			}
			deps = append(deps, bufYAMLDep{
				ref:             node.Value,
				depRange:        yamlNodeRange(node),
				inBlockSequence: inBlockSequence,
			})
		}
		return depsKeyLine, deps, &doc, nil
	}
	return 0, nil, &doc, nil
}
