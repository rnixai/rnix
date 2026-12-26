package skills

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/internal/types"
	pkgskills "github.com/rnixai/rnix/skills"
	"github.com/rnixai/rnix/vfs"
)

// skillRequest is the JSON structure expected by Write.
type skillRequest struct {
	Action       string `json:"action"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	AllowedTools string `json:"allowed_tools"`
	Body         string `json:"body"`
}

// SkillManageFile implements vfs.VFSFile for /dev/skills/manage.
type SkillManageFile struct {
	driver     *SkillManageDriver
	result     string // cached last operation result
	projectDir string
	callerPID  types.PID
}

// SetProjectConfig implements vfs.ProjectConfigAware.
func (f *SkillManageFile) SetProjectConfig(cfg any) {
	if pc, ok := cfg.(*config.ProjectConfig); ok && pc != nil {
		f.projectDir = pc.ProjectDir
	}
}

// SetCallerProcessInfo implements vfs.CallerProcessInfoAware.
func (f *SkillManageFile) SetCallerProcessInfo(pid types.PID, _ int) { f.callerPID = pid }

// Write processes a skill manage request (create/patch/delete).
func (f *SkillManageFile) Write(_ context.Context, data []byte) error {
	var req skillRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("invalid skill manage request: %w", err)
	}

	manager, err := f.driver.managerFor(f.projectDir)
	if err != nil {
		return err
	}
	var allowed pkgskills.ToolCheck
	if f.driver.checkTools != nil {
		allowed = func(tools []string) error { return f.driver.checkTools(f.callerPID, tools) }
	}

	switch req.Action {
	case "create":
		if req.Body == "" {
			return fmt.Errorf("body is required for create action")
		}
		err = manager.Create(req.Name, req.Description, req.AllowedTools, req.Body, allowed)
	case "patch":
		if req.Body == "" {
			return fmt.Errorf("body is required for patch action")
		}
		err = manager.Patch(req.Name, req.Body, allowed)
	case "delete":
		err = manager.Delete(req.Name)
	default:
		return fmt.Errorf("unknown action %q: must be create, patch, or delete", req.Action)
	}

	if err != nil {
		f.result = fmt.Sprintf("error: %s", err)
		return err
	}

	f.result = fmt.Sprintf("success: skill %q %sd", req.Name, req.Action)
	return nil
}

// Read returns the result from the last Write operation.
func (f *SkillManageFile) Read(length int) ([]byte, error) {
	return []byte(f.result), nil
}

// Close is a no-op.
func (f *SkillManageFile) Close() error { return nil }

// Stat returns file metadata for the skill manage device.
func (f *SkillManageFile) Stat() (vfs.FileStat, error) {
	return vfs.FileStat{
		Name:       "SkillManage",
		IsDevice:   true,
		DevicePath: "/dev/skills/manage",
	}, nil
}
