package terra

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/agent"
	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/LunaDeerTech/mcpc/internal/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// An accepted update belongs to Terra, not to the lifetime of a browser tab.
type lunaUpdateRunner struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	jobs   sync.WaitGroup
}

func newLunaUpdateRunner() *lunaUpdateRunner {
	ctx, cancel := context.WithCancel(context.Background())
	return &lunaUpdateRunner{ctx: ctx, cancel: cancel}
}

func (u *lunaUpdateRunner) run(fn func(context.Context)) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.ctx.Err() != nil {
		return false
	}
	u.jobs.Go(func() {
		ctx, cancel := context.WithTimeout(u.ctx, 3*time.Minute)
		defer cancel()
		fn(ctx)
	})
	return true
}

func (u *lunaUpdateRunner) close() {
	u.mu.Lock()
	u.cancel()
	u.mu.Unlock()
	u.jobs.Wait()
}

type lunaUpdateView struct {
	State          string `json:"state"`
	CurrentVersion string `json:"current_version"`
	TargetVersion  string `json:"target_version"`
	CanUpdate      bool   `json:"can_update"`
	Message        string `json:"message,omitempty"`
}

func (s *Server) updateView(luna *store.Luna, job store.LunaUpdate, hello protocol.Hello, online bool) lunaUpdateView {
	v := lunaUpdateView{CurrentVersion: luna.Version, TargetVersion: s.cfg.Version, State: "unavailable"}
	if online {
		v.CurrentVersion = hello.Version
	}
	switch {
	case luna.Revoked:
		v.Message = "设备已撤销。"
		return v
	case job.State == "updating":
		v.State, v.TargetVersion, v.Message = "updating", job.Target, "正在等待 Luna 以目标版本重新连接。"
		return v
	case job.State == "succeeded" && job.Target == v.TargetVersion && job.Target == v.CurrentVersion:
		v.State, v.Message = "succeeded", "已确认 Luna 以新版本重新连接。"
		return v
	}
	cmp, comparable := protocol.CompareLunaVersions(v.CurrentVersion, v.TargetVersion)
	switch {
	case !online:
		v.Message = "设备离线，请在 Luna 连接后更新。"
	case !slices.Contains(hello.Capabilities, protocol.LunaUpdateCapability):
		v.Message = "此 Luna 尚不支持面板更新，请先在设备上运行一次手动更新命令。"
	case !comparable:
		v.Message = "无法比较当前与目标版本，请使用正式发行版本或在设备上手动更新。"
	case cmp == 0:
		v.State, v.Message = "current", "当前已是平台提供的版本。"
	case cmp > 0:
		v.Message = "设备版本比平台提供的版本更新。"
	case hello.UpdateUnavailableReason != "":
		v.Message = "此设备需要手动更新。" + hello.UpdateUnavailableReason
	default:
		if _, err := s.lunaArtifact(hello.OS, hello.Arch, false); err != nil {
			v.Message = err.Error()
		} else {
			v.State, v.CanUpdate = "ready", true
		}
	}
	if (job.State == "failed" || job.State == "unconfirmed") && job.Target == v.TargetVersion && !(comparable && cmp == 0) {
		if v.Message == "" {
			v.Message = job.Message
		} else {
			v.Message = job.Message + " " + v.Message
		}
		v.State = job.State
	}
	return v
}

func (s *Server) handleLunaUpdate(w http.ResponseWriter, r *http.Request) {
	auth.NoStore(w)
	ctx, id := r.Context(), chi.URLParam(r, "luna_id")
	luna, err := s.store.GetLunaContext(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "设备不存在。"})
		return
	}
	if err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": "无法读取设备。"})
		return
	}
	job, err := s.store.LastLunaUpdate(ctx, id)
	if err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": "无法读取更新状态。"})
		return
	}
	if job.State == "updating" && time.Since(job.StartedAt) >= 10*time.Minute {
		const message = "等待更新确认超时，结果未知。请核对设备当前版本后重试。"
		if err = s.store.FinishLunaUpdate(ctx, id, job.ID, "unconfirmed", message); err == nil {
			job, err = s.store.LastLunaUpdate(ctx, id)
		}
		if err != nil {
			auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": "无法读取更新状态。"})
			return
		}
	}
	hello, online := s.broker.Status(id)
	view := s.updateView(luna, job, hello, online)
	switch {
	case r.Method == http.MethodGet:
		auth.JSON(w, http.StatusOK, view)
	case view.State == "updating":
		auth.JSON(w, http.StatusAccepted, view)
	case !view.CanUpdate:
		auth.JSON(w, http.StatusConflict, map[string]string{"error": view.Message})
	default:
		sha, err := s.lunaArtifact(hello.OS, hello.Arch, true)
		if err != nil {
			auth.JSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		req := protocol.LunaUpdateRequest{ID: uuid.NewString(), Version: view.TargetVersion, SHA256: sha}
		started, err := s.store.TryStartLunaUpdate(ctx, id, view.CurrentVersion, job.ID, req.ID, req.Version)
		if err != nil {
			auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": "无法保存更新请求。"})
			return
		}
		if !started {
			// A competing request or reconnect won the compare-and-swap.
			latest, err := s.store.LastLunaUpdate(ctx, id)
			if err == nil && latest.State == "updating" {
				auth.JSON(w, http.StatusAccepted, s.updateView(luna, latest, hello, online))
				return
			}
			auth.JSON(w, http.StatusConflict, map[string]string{"error": "设备状态已变化，请刷新后再试。"})
			return
		}
		if !s.updates.run(func(ctx context.Context) { s.dispatchLunaUpdate(ctx, id, req) }) {
			_ = s.store.FinishLunaUpdate(ctx, id, req.ID, "failed", "平台正在关闭，未发送更新请求。")
			auth.JSON(w, http.StatusServiceUnavailable, map[string]string{"error": "平台正在关闭，未发送更新请求。"})
			return
		}
		view.State, view.CanUpdate, view.Message = "updating", false, "已创建更新请求，等待设备确认。"
		auth.JSON(w, http.StatusAccepted, view)
	}
}

func (s *Server) dispatchLunaUpdate(ctx context.Context, id string, req protocol.LunaUpdateRequest) {
	reply, err := s.broker.RequestLunaUpdate(ctx, id, req)
	if errors.Is(err, agent.ErrOffline) || errors.Is(err, agent.ErrUpdateUnsupported) {
		// These errors are returned by the broker before it sends any frame.
		reply = protocol.Response{Message: "设备已断开连接或不支持面板更新，未发送更新请求。"}
	} else if err != nil {
		// The update may have restarted Luna before its receipt reached Terra.
		// Do not dispatch again. A later authenticated Hello or installer
		// failure will resolve the persisted request even after a Terra restart.
		log.Printf("Luna update %s for %s: awaiting device confirmation: %v", req.ID, id, err)
		return
	}
	if !reply.OK {
		message := strings.TrimSpace(reply.Message)
		if message == "" {
			message = "Luna 拒绝了更新请求。"
		}
		if err := s.store.FinishLunaUpdate(ctx, id, req.ID, "failed", message); err != nil {
			log.Printf("store failure for Luna update %s: %v", req.ID, err)
		}
	}
}
