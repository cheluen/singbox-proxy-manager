package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"sb-proxy/backend/backup"
	appdb "sb-proxy/backend/database"
	"sb-proxy/backend/models"
	"sb-proxy/backend/services"
)

func (h *Handler) RegisterBackupRoutes(routes *gin.RouterGroup) {
	routes.POST("/backup/export", h.ExportBackup)
	routes.POST("/backup/inspect", h.InspectBackup)
	routes.POST("/backup/import", h.ImportBackup)
}

func writeBackupError(c *gin.Context, err error) {
	var typed *backup.BackupError
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "上传内容超过大小限制", "code": "upload_too_large"})
	case errors.Is(err, services.ErrConfigRejected):
		c.JSON(http.StatusBadRequest, gin.H{"error": "sing-box 拒绝候选配置，导入已回滚", "code": "runtime_config_rejected"})
	case errors.As(err, &typed):
		status := http.StatusBadRequest
		switch typed.Code {
		case backup.CodeUnsupportedVersion:
			status = http.StatusUnprocessableEntity
		case backup.CodeCorruptedSourceData:
			status = http.StatusInternalServerError
		}
		c.JSON(status, typed)
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "备份操作失败，请检查数据库、文件权限和内核运行状态", "code": "backup_failed"})
	}
}

func invalidBackupRequest(message string) error {
	return &backup.BackupError{Code: backup.CodeInvalidRequest, Message: message}
}

func readBackupJSON(reader io.Reader, input any) error {
	decoder := json.NewDecoder(reader)
	err := decoder.Decode(input)
	if err == nil {
		err = decoder.Decode(&json.RawMessage{})
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return err
	}
	return invalidBackupRequest("请求 JSON 无效")
}

func (h *Handler) ExportBackup(c *gin.Context) {
	var input struct {
		Passphrase string   `json:"passphrase"`
		Confirm    string   `json:"passphrase_confirm"`
		Modules    []string `json:"modules"`
		Keys       *bool    `json:"include_keys"`
		Risk       bool     `json:"acknowledge_risk"`
	}
	if err := readBackupJSON(c.Request.Body, &input); err != nil {
		writeBackupError(c, err)
		return
	}
	if input.Passphrase != input.Confirm {
		writeBackupError(c, invalidBackupRequest("两次输入的备份口令不一致"))
		return
	}
	exported, err := backup.Export(c.Request.Context(), h.db, input.Passphrase, backup.ExportOptions{Modules: input.Modules, IncludeKeys: input.Keys == nil || *input.Keys, AcknowledgeRisk: input.Risk})
	if err != nil {
		writeBackupError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	if c.Query("download") == "1" {
		c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, exported.Filename))
		c.Data(http.StatusOK, "application/octet-stream", []byte(exported.Content))
		return
	}
	c.JSON(http.StatusOK, exported)
}

type backupUpload struct {
	Content    string   `json:"content"`
	Passphrase string   `json:"passphrase"`
	Modules    []string `json:"modules"`
	Risk       bool     `json:"acknowledge_risk"`
}

func readBackupUpload(c *gin.Context) (*backup.Bundle, backupUpload, error) {
	var input backupUpload
	var content []byte
	switch c.ContentType() {
	case "application/json":
		if err := readBackupJSON(c.Request.Body, &input); err != nil {
			return nil, input, err
		}
		content, input.Content = []byte(input.Content), ""
	case "multipart/form-data":
		if err := c.Request.ParseMultipartForm(1 << 20); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				return nil, input, err
			}
			return nil, input, invalidBackupRequest("上传表单无效")
		}
		form := c.Request.MultipartForm
		defer func() { _ = form.RemoveAll() }()
		input.Passphrase = c.Request.PostForm.Get("passphrase")
		if raw := c.Request.PostForm.Get("acknowledge_risk"); raw != "" {
			var err error
			if input.Risk, err = strconv.ParseBool(raw); err != nil {
				return nil, input, invalidBackupRequest("风险确认值无效")
			}
		}
		for _, raw := range form.Value["modules"] {
			raw = strings.TrimSpace(raw)
			if strings.HasPrefix(raw, "[") {
				var modules []string
				if err := json.Unmarshal([]byte(raw), &modules); err != nil {
					return nil, input, invalidBackupRequest("模块列表无效")
				}
				if input.Modules == nil {
					input.Modules = []string{}
				}
				input.Modules = append(input.Modules, modules...)
			} else {
				for module := range strings.SplitSeq(raw, ",") {
					input.Modules = append(input.Modules, strings.TrimSpace(module))
				}
			}
		}
		file, _, err := c.Request.FormFile("file")
		if err != nil {
			return nil, input, invalidBackupRequest("请选择备份文件")
		}
		defer file.Close()
		if content, err = io.ReadAll(file); err != nil {
			return nil, input, err
		}
	default:
		return nil, input, invalidBackupRequest("请使用 JSON 或 multipart/form-data 上传备份")
	}
	bundle, err := backup.Decrypt(content, input.Passphrase)
	return bundle, input, err
}

func (h *Handler) InspectBackup(c *gin.Context) {
	bundle, _, err := readBackupUpload(c)
	if err != nil {
		writeBackupError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, bundle.Inspect())
}

func (h *Handler) ImportBackup(c *gin.Context) {
	bundle, input, err := readBackupUpload(c)
	if err != nil {
		writeBackupError(c, err)
		return
	}
	result, err := h.RestoreBackup(c.Request.Context(), bundle, input.Modules, input.Risk, true)
	if err != nil {
		writeBackupError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, result)
}

func (h *Handler) RestoreBackup(ctx context.Context, bundle *backup.Bundle, modules []string, risk, live bool) (*backup.Result, error) {
	h.nodeWriteMu.Lock()
	defer h.nodeWriteMu.Unlock()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	plan, err := backup.Plan(ctx, tx, bundle, modules, risk)
	if err != nil {
		return nil, err
	}
	if plan.Result.Summary.Groups.Added+plan.Result.Summary.Groups.Replaced+plan.Result.Summary.Nodes.Added+plan.Result.Summary.Nodes.Replaced == 0 && !plan.Result.Summary.Settings.Updated {
		if err := plan.Apply(ctx, tx, appdb.DialectFor(h.db)); err != nil {
			return nil, err
		}
		return &plan.Result, tx.Commit()
	}
	localNodes, err := models.LoadProxyNodes(ctx, tx)
	if err != nil {
		return nil, err
	}
	localSettings, err := models.LoadRuntimeSettings(ctx, tx)
	if err != nil {
		return nil, err
	}
	nodes, settings, groups := plan.RuntimeState(localNodes, localSettings)
	if err := reconcilePolicyList(nodes, groups, false, true, nil); err != nil {
		return nil, err
	}
	if sameBackupRuntime(localNodes, nodes, localSettings, settings) {
		if err := h.writeBackup(ctx, tx, plan); err != nil {
			return nil, err
		}
		return &plan.Result, tx.Commit()
	}
	before, err := captureNodeMutationTables(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := tx.Rollback(); err != nil {
		return nil, err
	}
	applier := services.NewRuntimeApplier(h.singBoxService)
	candidate, err := applier.PrepareContext(ctx, nodes, settings)
	if err != nil {
		return nil, fmt.Errorf("内核校验失败，已取消导入: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := backup.SaveRuntimeConfig(h.singBoxService.ConfigPath(), time.Now())
	if err != nil {
		return nil, err
	}
	if path != "" {
		plan.Result.BackupPaths = append(plan.Result.BackupPaths, path)
	}
	var running *services.RuntimeApplyTransaction
	if live {
		running, err = applier.Begin(candidate)
		if err != nil {
			return nil, err
		}
	} else {
		plan.Result.Warnings = append(plan.Result.Warnings, "离线恢复已校验配置，启动或重启 spm 后生效")
	}
	if err := h.commitBackup(ctx, before, plan); err != nil {
		if rollbackErr := running.Rollback(); rollbackErr != nil {
			return nil, errors.Join(err, rollbackErr)
		}
		return nil, err
	}
	running.Commit()
	return &plan.Result, nil
}

func (h *Handler) commitBackup(ctx context.Context, before []nodeMutationTable, plan *backup.RestorePlan) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := captureNodeMutationTables(ctx, tx)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, before) {
		return invalidBackupRequest("准备恢复期间本机数据发生变化，请重试")
	}
	if err := h.writeBackup(ctx, tx, plan); err != nil {
		return err
	}
	return tx.Commit()
}

func (h *Handler) writeBackup(ctx context.Context, tx *sql.Tx, plan *backup.RestorePlan) error {
	if err := plan.Apply(ctx, tx, appdb.DialectFor(h.db)); err != nil {
		return err
	}
	nodes, err := models.LoadProxyNodes(ctx, tx)
	if err != nil {
		return err
	}
	return reconcilePolicyMembers(ctx, tx, nodes, false, true)
}

func sameBackupRuntime(before, after []models.ProxyNode, previous, next models.Settings) bool {
	route := func(node models.ProxyNode) models.ProxyNode {
		return models.ProxyNode{ID: node.ID, GroupID: node.GroupID, Type: node.Type, Name: node.Name, Enabled: node.Enabled, Config: node.Config, InboundPort: node.InboundPort, InboundMode: node.InboundMode, Username: node.Username, Password: node.Password, TCPReuseEnabled: node.TCPReuseEnabled, UpstreamMode: node.UpstreamMode, UpstreamType: node.UpstreamType, UpstreamConfig: node.UpstreamConfig}
	}
	if !slices.EqualFunc(before, after, func(left, right models.ProxyNode) bool { return route(left) == route(right) }) {
		return false
	}
	active := func(settings models.Settings) models.Settings {
		result := models.Settings{InboundTLSCertPath: settings.InboundTLSCertPath, InboundTLSKeyPath: settings.InboundTLSKeyPath, GroupUpstreams: map[int]models.GroupUpstream{}}
		if settings.GlobalUpstreamEnabled {
			result.GlobalUpstreamEnabled, result.GlobalUpstreamType, result.GlobalUpstreamConfig = true, settings.GlobalUpstreamType, settings.GlobalUpstreamConfig
		}
		for id, upstream := range settings.GroupUpstreams {
			if upstream.Enabled {
				result.GroupUpstreams[id] = upstream
			}
		}
		return result
	}
	return reflect.DeepEqual(active(previous), active(next))
}
