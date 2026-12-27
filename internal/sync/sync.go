package sync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"gopkg.in/yaml.v3"

	"synapse/internal/db"
	"synapse/internal/kuma"
	"synapse/internal/logging"
	"synapse/internal/npm"
)

var tracer = otel.Tracer("sync")

// EnvironmentRaw handles both array (["A=b"]) and map ({A: b}) formats.
type EnvironmentRaw []string

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (e *EnvironmentRaw) UnmarshalYAML(value *yaml.Node) error {
	var slice []string
	if err := value.Decode(&slice); err == nil {
		*e = slice
		return nil
	}
	var m map[string]string
	if err := value.Decode(&m); err == nil {
		*e = make([]string, 0, len(m))
		for k, v := range m {
			*e = append(*e, k+"="+v)
		}
		return nil
	}
	// Try single string as fallback
	var s string
	if err := value.Decode(&s); err == nil {
		*e = []string{s}
		return nil
	}
	return fmt.Errorf("environment: expected array, map, or string")
}

// LabelsRaw handles both map ({key: value}) and array (["KEY=VALUE"]) formats.
type LabelsRaw map[string]string

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (l *LabelsRaw) UnmarshalYAML(value *yaml.Node) error {
	var m map[string]string
	if err := value.Decode(&m); err == nil {
		*l = LabelsRaw(m)
		return nil
	}
	var slice []string
	if err := value.Decode(&slice); err == nil {
		*l = make(LabelsRaw)
		for _, item := range slice {
			if k, v, ok := strings.Cut(item, "="); ok {
				(*l)[k] = v
			}
		}
		return nil
	}
	return fmt.Errorf("labels: expected map or array of KEY=VALUE strings")
}

// PortsRaw handles both short syntax (["80:80"]) and long syntax ([{published: 80, target: 80}]) formats.
type PortsRaw []string

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (p *PortsRaw) UnmarshalYAML(value *yaml.Node) error {
	var ss []string
	if err := value.Decode(&ss); err == nil {
		*p = PortsRaw(ss)
		return nil
	}
	var maps []map[string]any
	if err := value.Decode(&maps); err == nil {
		*p = make(PortsRaw, 0, len(maps))
		for _, m := range maps {
			var s string
			if published, ok := m["published"]; ok {
				s = fmt.Sprintf("%v", published)
			}
			if target, ok := m["target"]; ok {
				if s != "" {
					s += ":"
				}
				s += fmt.Sprintf("%v", target)
			}
			if protocol, ok := m["protocol"]; ok {
				s += "/" + fmt.Sprintf("%v", protocol)
			}
			if s == "" {
				s = fmt.Sprintf("%v", m)
			}
			*p = append(*p, s)
		}
		return nil
	}
	return fmt.Errorf("ports: expected array of strings or array of maps")
}

// VolumesRaw handles both short syntax (["/host:/container"]) and long syntax ([{type: bind, source: ..., target: ...}]) formats.
type VolumesRaw []string

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (v *VolumesRaw) UnmarshalYAML(value *yaml.Node) error {
	var ss []string
	if err := value.Decode(&ss); err == nil {
		*v = VolumesRaw(ss)
		return nil
	}
	var maps []map[string]any
	if err := value.Decode(&maps); err == nil {
		*v = make(VolumesRaw, 0, len(maps))
		for _, m := range maps {
			source, _ := m["source"].(string)
			target, _ := m["target"].(string)
			if source != "" && target != "" {
				*v = append(*v, source+":"+target)
			} else {
				*v = append(*v, fmt.Sprintf("%v", m))
			}
		}
		return nil
	}
	return fmt.Errorf("volumes: expected array of strings or array of maps")
}

// DependsOnRaw handles both array (["service"]) and map ({service: {condition: ...}}) formats.
type DependsOnRaw []string

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (d *DependsOnRaw) UnmarshalYAML(value *yaml.Node) error {
	var ss []string
	if err := value.Decode(&ss); err == nil {
		*d = DependsOnRaw(ss)
		return nil
	}
	var m map[string]any
	if err := value.Decode(&m); err == nil {
		*d = make(DependsOnRaw, 0, len(m))
		for k := range m {
			*d = append(*d, k)
		}
		return nil
	}
	return fmt.Errorf("depends_on: expected array or map")
}

// CommandRaw handles both string and array (["executable", "arg"]) formats.
type CommandRaw string

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (c *CommandRaw) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err == nil {
		*c = CommandRaw(s)
		return nil
	}
	var ss []string
	if err := value.Decode(&ss); err == nil {
		*c = CommandRaw(strings.Join(ss, " "))
		return nil
	}
	return fmt.Errorf("command: expected string or array of strings")
}

// EntrypointRaw handles both string and array (["executable", "arg"]) formats.
type EntrypointRaw string

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (e *EntrypointRaw) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err == nil {
		*e = EntrypointRaw(s)
		return nil
	}
	var ss []string
	if err := value.Decode(&ss); err == nil {
		*e = EntrypointRaw(strings.Join(ss, " "))
		return nil
	}
	return fmt.Errorf("entrypoint: expected string or array of strings")
}

type ServiceDef struct {
	ContainerName string         `yaml:"container_name"`
	HealthCheck   *HealthDef     `yaml:"healthcheck"`
	NetworkMode   string         `yaml:"network_mode"`
	Image         string         `yaml:"image,omitempty"`
	Ports         PortsRaw       `yaml:"ports,omitempty"`
	Environment   EnvironmentRaw `yaml:"environment,omitempty"`
	Volumes       VolumesRaw     `yaml:"volumes,omitempty"`
	DependsOn     DependsOnRaw   `yaml:"depends_on,omitempty"`
	Labels        LabelsRaw      `yaml:"labels,omitempty"`
	Restart       string         `yaml:"restart,omitempty"`
	Command       CommandRaw     `yaml:"command,omitempty"`
	Entrypoint    EntrypointRaw  `yaml:"entrypoint,omitempty"`
	User          string         `yaml:"user,omitempty"`
	WorkingDir    string         `yaml:"working_dir,omitempty"`
}

type HealthDef struct {
	Test        any    `yaml:"test"`
	Interval    string `yaml:"interval,omitempty"`
	Timeout     string `yaml:"timeout,omitempty"`
	Retries     int    `yaml:"retries,omitempty"`
	StartPeriod string `yaml:"start_period,omitempty"`
}

type Compose struct {
	Services map[string]ServiceDef `yaml:"services"`
}

type Progress struct {
	Total   int    `json:"total"`
	Current int    `json:"current"`
	Status  string `json:"status"`
	Message string `json:"message"`
	Added   int    `json:"added"`
	Updated int    `json:"updated,omitempty"`
	Skipped int    `json:"skipped"`
	Failed  int    `json:"failed"`
	RunID   int64  `json:"run_id"`
	Source  string `json:"source"`
}

// syncMonitorDrift lists fields where a live Kuma monitor differs from the
// desired sync state. Unlike monitorDrift (used by reconcile, which owns every
// managed monitor), unknown or empty live fields mean "no opinion": legacy or
// adopted monitors with only a Name and Type are never forcibly edited, but
// real drift is still detected.
func syncMonitorDrift(live kuma.KumaMonitor, monitorType, url, container string, interval int) []string {
	var d []string
	if live.Type != monitorType {
		d = append(d, "type")
	}
	if monitorType == "http" && live.URL != "" && live.URL != url {
		d = append(d, "url")
	}
	if monitorType == "docker" && live.DockerContainer != "" && live.DockerContainer != container {
		d = append(d, "docker_container")
	}
	if live.Interval > 0 && interval > 0 && live.Interval != interval {
		d = append(d, "interval")
	}
	return d
}

type ProgressFn func(p Progress)

type ServiceInfo struct {
	Name          string            `json:"name"`
	ContainerName string            `json:"container_name"`
	MonitorType   string            `json:"type"`
	URL           string            `json:"url,omitempty"`
	InKuma        bool              `json:"in_kuma"`
	KumaID        int               `json:"kuma_id,omitempty"`
	Image         string            `json:"image,omitempty"`
	Ports         []string          `json:"ports,omitempty"`
	Environment   []string          `json:"environment,omitempty"`
	Volumes       []string          `json:"volumes,omitempty"`
	DependsOn     []string          `json:"depends_on,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Restart       string            `json:"restart,omitempty"`
	Command       string            `json:"command,omitempty"`
	Entrypoint    string            `json:"entrypoint,omitempty"`
	User          string            `json:"user,omitempty"`
	WorkingDir    string            `json:"working_dir,omitempty"`
	HealthCheck   *HealthCheckInfo  `json:"healthcheck,omitempty"`

	// ContainerState / ContainerStatus are populated from the Docker Engine
	// (not the compose file) when the daemon is reachable.
	ContainerState  string `json:"container_state,omitempty"`
	ContainerStatus string `json:"container_status,omitempty"`
}

type HealthCheckInfo struct {
	Test        any    `json:"test,omitempty"`
	Interval    string `json:"interval,omitempty"`
	Timeout     string `json:"timeout,omitempty"`
	Retries     int    `json:"retries,omitempty"`
	StartPeriod string `json:"start_period,omitempty"`
}

type ProxyInfo struct {
	CNAME            string `json:"cname"`
	Container        string `json:"container"`
	InKuma           bool   `json:"in_kuma"`
	KumaID           int    `json:"kuma_id,omitempty"`
	SourceInstanceID int    `json:"source_instance_id,omitempty"`
}

// extractTestString joins healthcheck.Test into a single string for regex matching.
func extractTestString(test any) string {
	switch v := test.(type) {
	case []any:
		var parts []string
		for _, t := range v {
			parts = append(parts, fmt.Sprintf("%v", t))
		}
		return strings.Join(parts, " ")
	case string:
		return v
	default:
		return ""
	}
}

// urlSuffixRx matches the optional port and path portion of a URL (starting after the host).
var urlSuffixRx = regexp.MustCompile(`(?::(\d+))?(/[^\s"']*)?`)

// ParseHealthcheck extracts a monitor URL from a docker-compose healthcheck definition.
//
// It supports these patterns:
//   - CMD curl/wget http://localhost:PORT/PATH
//   - CMD-SHELL curl/wget http://localhost:PORT/PATH || exit 1
//   - String healthcheck: curl -f http://localhost:PORT/PATH
//   - Non-localhost URLs (service names / container names) used as-is
//
// For localhost URLs, the host is rewritten to the service/container name so that
// Uptime Kuma can reach it via the Docker internal network. For non-localhost URLs
// the URL is returned unchanged.
func ParseHealthcheck(name string, svc ServiceDef) string {
	if svc.HealthCheck == nil {
		return ""
	}

	testStr := extractTestString(svc.HealthCheck.Test)
	if testStr == "" {
		return ""
	}

	// First try: match localhost / 127.0.0.1 URLs.
	// Extract port and path, then reconstruct with container/service name as host.
	reLocal := regexp.MustCompile(`https?://(?:localhost|127\.0\.0\.1)(?::(\d+))?(/[^\s"']*)?`)
	if m := reLocal.FindStringSubmatch(testStr); m != nil {
		port := "80"
		if m[1] != "" {
			port = m[1]
		}
		path := "/"
		if m[2] != "" {
			path = m[2]
		}

		hostname := name
		if svc.NetworkMode != "" {
			if len(svc.NetworkMode) > 8 && svc.NetworkMode[:8] == "service:" {
				hostname = svc.NetworkMode[8:]
			}
		} else if svc.ContainerName != "" {
			hostname = svc.ContainerName
		}

		return fmt.Sprintf("http://%s:%s%s", hostname, port, path)
	}

	// Second try: non-localhost URL (e.g. service-name:port/path).
	// These are already valid Docker-internal URLs, so use them as-is.
	reSvc := regexp.MustCompile(`https?://([^/\s"':]+)(?::(\d+))?(/[^\s"']*)?`)
	if m := reSvc.FindStringSubmatch(testStr); m != nil {
		host := m[1]
		port := "80"
		if m[2] != "" {
			port = m[2]
		}
		path := "/"
		if m[3] != "" {
			path = m[3]
		}
		return fmt.Sprintf("http://%s:%s%s", host, port, path)
	}

	return ""
}

func LoadServices(path string) (map[string]ServiceDef, error) {
	start := time.Now()
	logging.LogDebug("sync", "Loading compose file",
		slog.String("path", path),
	)
	data, err := os.ReadFile(path)
	if err != nil {
		logging.LogError("sync", "Failed to read compose file",
			slog.String("path", path),
			slog.String("error", err.Error()),
			slog.String("error_kind", "not_found"),
			slog.Duration("duration", time.Since(start)),
		)
		return nil, err
	}
	fileSize := len(data)
	var c Compose
	if err := yaml.Unmarshal(data, &c); err != nil {
		// Try to extract line number from yaml error
		errStr := err.Error()
		errLine := 0
		if _, serr := fmt.Sscanf(errStr, "yaml: line %d:", &errLine); serr != nil {
			// Try alternate format
			fmt.Sscanf(errStr, "line %d:", &errLine)
		}
		logging.LogError("sync", "Failed to parse compose file",
			slog.String("path", path),
			slog.Int("file_size_bytes", fileSize),
			slog.String("error", errStr),
			slog.Int("yaml_error_line", errLine),
			slog.String("error_kind", "parse"),
			slog.Duration("duration", time.Since(start)),
		)
		return nil, err
	}
	logging.LogInfo("sync", "Loaded compose file",
		slog.String("path", path),
		slog.Int("file_size_bytes", fileSize),
		slog.Int("service_count", len(c.Services)),
		slog.Duration("duration", time.Since(start)),
	)
	return c.Services, nil
}

func GetDockerServicesWithStatus(ctx context.Context, composePath string, instances []kuma.InstanceResult) ([]ServiceInfo, error) {
	_, span := tracer.Start(ctx, "GetDockerServicesWithStatus",
		trace.WithAttributes(attribute.String("compose_path", composePath)),
	)
	defer span.End()

	start := time.Now()
	logging.LogDebug("sync", "Getting Docker services with status",
		slog.String("compose_path", composePath),
		slog.Int("kuma_instances", len(instances)),
	)

	services, err := LoadServices(composePath)
	if err != nil {
		return nil, err
	}

	// Read every instance's monitors once. A failed or timed-out read is
	// skipped for linkage only; the compose-derived service list is still
	// returned so a slow Kuma instance cannot blank out the dashboard.
	var indexes []*MonitorIndex
	for _, res := range instances {
		if err := ctx.Err(); err != nil {
			logging.LogWarn("sync", "Kuma query interrupted, returning services without full monitor linkage",
				slog.String("error", err.Error()),
			)
			break
		}
		if res.Err != nil || res.Client == nil {
			continue
		}
		monitors, merr := res.Client.Monitors(ctx)
		if merr != nil {
			logging.LogWarn("sync", "Failed to fetch monitors from Kuma instance, skipping",
				slog.Int("instance_id", res.InstanceID),
				slog.String("error", merr.Error()),
			)
			continue
		}
		indexes = append(indexes, BuildMonitorIndex(monitors))
	}

	var result []ServiceInfo
	for name, svc := range services {
		displayName := svc.ContainerName
		if displayName == "" {
			displayName = name
		}

		url := ParseHealthcheck(name, svc)
		monitorType := "docker"
		if url != "" {
			monitorType = "http"
		}

		info := ServiceInfo{
			Name:          name,
			ContainerName: displayName,
			MonitorType:   monitorType,
			URL:           url,
			Image:         svc.Image,
			Ports:         svc.Ports,
			Environment:   svc.Environment,
			Volumes:       svc.Volumes,
			DependsOn:     svc.DependsOn,
			Labels:        svc.Labels,
			Restart:       svc.Restart,
			Command:       string(svc.Command),
			Entrypoint:    string(svc.Entrypoint),
			User:          svc.User,
			WorkingDir:    svc.WorkingDir,
		}

		if svc.HealthCheck != nil {
			info.HealthCheck = &HealthCheckInfo{
				Test:        svc.HealthCheck.Test,
				Interval:    svc.HealthCheck.Interval,
				Timeout:     svc.HealthCheck.Timeout,
				Retries:     svc.HealthCheck.Retries,
				StartPeriod: svc.HealthCheck.StartPeriod,
			}
		}

		// External-id match first; the merged view is "present in ANY
		// instance", with the earliest instance winning for display fields.
		for _, ix := range indexes {
			if km := ix.Find(ExternalID{Type: monitorType, Service: name}, displayName); km != nil {
				info.InKuma = true
				info.KumaID = km.ID
				break
			}
		}

		result = append(result, info)
	}

	logging.LogInfo("sync", "Docker services with status",
		slog.Int("service_count", len(result)),
		slog.Duration("duration", time.Since(start)),
	)
	return result, nil
}

// GetNPMProxyEntries fetches proxy entries across all NPM instances, merged with dedup (first CNAME wins by instance ID order).
// Per-instance fetch failures are logged and collected; when at least one instance fails the
// aggregate error is returned together with any partial results (empty when all instances fail).
func GetNPMProxyEntries(npmClients []npm.InstanceClient) ([]npm.ProxyEntry, error) {
	seen := make(map[string]bool)
	var result []npm.ProxyEntry
	var errs []error
	for _, nc := range npmClients {
		entries, err := nc.Client.GetProxyHosts(context.Background())
		if err != nil {
			logging.LogError("sync", "Failed to fetch proxy entries from NPM instance",
				slog.Int("instance_id", nc.InstanceID),
				slog.String("error", err.Error()),
			)
			errs = append(errs, fmt.Errorf("instance %d: %w", nc.InstanceID, err))
			continue
		}
		for _, e := range entries {
			if seen[e.CNAME] {
				continue
			}
			seen[e.CNAME] = true
			e.SourceInstanceID = nc.InstanceID
			result = append(result, e)
		}
	}
	if len(errs) == 0 {
		return result, nil
	}
	return result, errors.Join(errs...)
}

func GetNPMProxiesWithStatus(ctx context.Context, npmClients []npm.InstanceClient, instances []kuma.InstanceResult) ([]ProxyInfo, error) {
	_, span := tracer.Start(ctx, "GetNPMProxiesWithStatus",
		trace.WithAttributes(attribute.Int("npm_instance_count", len(npmClients))),
	)
	defer span.End()

	start := time.Now()
	logging.LogDebug("sync", "Getting NPM proxies with Kuma status",
		slog.Int("npm_instances", len(npmClients)),
		slog.Int("kuma_instances", len(instances)),
	)

	// Fan out across all NPM instances, merge with dedup (first CNAME wins by instance ID order).
	seen := make(map[string]bool)
	var npmEntries []npm.ProxyEntry
	var npmErrs []error
	for _, nc := range npmClients {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		entries, err := nc.Client.GetProxyHosts(ctx)
		if err != nil {
			logging.LogError("sync", "Failed to fetch proxy hosts from NPM instance",
				slog.Int("instance_id", nc.InstanceID),
				slog.String("error", err.Error()),
			)
			npmErrs = append(npmErrs, fmt.Errorf("instance %d: %w", nc.InstanceID, err))
			continue
		}
		for _, e := range entries {
			if seen[e.CNAME] {
				continue
			}
			seen[e.CNAME] = true
			e.SourceInstanceID = nc.InstanceID
			npmEntries = append(npmEntries, e)
		}
	}

	// Read each Kuma instance once; a failed read contributes no linkage.
	var indexes []*MonitorIndex
	for _, res := range instances {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		if res.Err != nil || res.Client == nil {
			continue
		}
		monitors, err := res.Client.Monitors(ctx)
		if err != nil {
			logging.LogWarn("sync", "Failed to fetch monitors from Kuma instance, skipping",
				slog.Int("instance_id", res.InstanceID),
				slog.String("error", err.Error()),
			)
			continue
		}
		indexes = append(indexes, BuildMonitorIndex(monitors))
	}

	result := make([]ProxyInfo, 0, len(npmEntries))
	for _, e := range npmEntries {
		info := ProxyInfo{
			CNAME:            e.CNAME,
			Container:        e.Container,
			SourceInstanceID: e.SourceInstanceID,
		}

		for _, ix := range indexes {
			if km := ix.Find(ExternalID{Type: "http", Service: e.CNAME}, e.CNAME); km != nil {
				info.InKuma = true
				info.KumaID = km.ID
				break
			}
		}

		result = append(result, info)
	}

	logging.LogInfo("sync", "NPM proxies with status",
		slog.Int("proxy_count", len(result)),
		slog.Duration("duration", time.Since(start)),
	)
	if len(npmErrs) == 0 {
		return result, nil
	}
	return result, errors.Join(npmErrs...)
}

func RunDockerSync(ctx context.Context, composePath string, instances []kuma.InstanceResult, database *db.DB, onProgress ProgressFn) db.SyncRun {
	_, span := tracer.Start(ctx, "RunDockerSync",
		trace.WithAttributes(attribute.String("compose_path", composePath)),
	)
	defer span.End()

	emit := func(p Progress) {
		if onProgress != nil {
			onProgress(p)
		}
	}

	syncStart := time.Now()
	logging.LogInfo("sync", "Starting Docker sync",
		slog.String("compose_path", composePath),
		slog.Int("kuma_instances", len(instances)),
	)

	run := db.SyncRun{
		Source:    "docker",
		Status:    "running",
		StartedAt: time.Now(),
	}
	id, err := database.CreateSyncRun(&run)
	if err != nil {
		logging.LogError("sync", "Failed to create Docker sync run",
			slog.String("error", err.Error()),
		)
		return db.SyncRun{Source: "docker", Status: "error", ErrorMessage: err.Error()}
	}
	run.ID = id

	if len(instances) == 0 {
		msg := "no Kuma instances configured"
		database.FinishSyncRun(id, "error", 0, 0, 0, msg)
		run.Status = "error"
		run.ErrorMessage = msg
		return run
	}

	services, err := LoadServices(composePath)
	if err != nil {
		database.FinishSyncRun(id, "error", 0, 0, 0, err.Error())
		run.Status = "error"
		run.ErrorMessage = err.Error()
		return run
	}
	run.TotalServices = len(services)
	logging.LogInfo("sync", "Docker sync loaded services",
		slog.Int("service_count", len(services)),
	)

	totalWork := len(services) * len(instances)

	emit(Progress{RunID: id, Source: "docker", Total: totalWork, Status: "fetching_monitors", Message: "Fetching existing monitors and Docker hosts..."})

	// Per-instance setup: read monitors once, build the external-id index and
	// resolve a docker host. A read failure or a suspiciously empty list skips
	// every write for that instance (W2) and is recorded as an instance error.
	states := newInstanceStates(instances)
	expected := monitorCountByInstance(database)
	for _, st := range states {
		st.loadMonitors(ctx, expected[st.ID])
		if !st.live() {
			continue
		}
		// Resolve a valid docker_host FK id. Kuma's monitor.docker_host
		// references docker_host(id); 0 would trip a SQLite FK violation, so
		// pick the first configured host if any. Failure is not fatal: the
		// adapter omits a zero host.
		if hosts, herr := st.API.DockerHosts(ctx); herr == nil && len(hosts) > 0 {
			st.dockerHostID = hosts[0].ID
		}
	}

	added := 0
	updated := 0
	skipped := 0
	failed := 0
	current := 0

	for name, svc := range services {
		displayName := svc.ContainerName
		if displayName == "" {
			displayName = name
		}

		monitorType, url, containerID, interval := desiredMonitor(name, svc)
		eid := ExternalID{Type: monitorType, Service: name}

		for _, st := range states {
			current++

			if !st.live() {
				continue
			}

			if found := st.idx.Find(eid, displayName); found != nil {
				drift := syncMonitorDrift(*found, monitorType, url, containerID, interval)
				if len(drift) == 0 {
					skipped++
					// Key the matched monitor in the DB too, so a name/external-id
					// adoption is never re-created later.
					if uerr := database.UpsertMonitor(&db.Monitor{
						Name:            displayName,
						ServiceName:     name,
						MonitorType:     monitorType,
						URL:             url,
						DockerContainer: svc.ContainerName,
						KumaID:          found.ID,
						KumaInstanceID:  st.ID,
						CreatedAt:       time.Now(),
					}); uerr != nil {
						logging.LogWarn("sync", "Failed to record matched monitor",
							slog.String("service", displayName),
							slog.Int("instance_id", st.ID),
							slog.String("error", uerr.Error()),
						)
					}
					emit(Progress{RunID: id, Source: "docker", Total: totalWork, Current: current,
						Status: "skipping", Message: fmt.Sprintf("Skipping %s on instance %d (already exists)", displayName, st.ID),
						Added: added, Updated: updated, Skipped: skipped, Failed: failed})
					continue
				}

				spec := kuma.MonitorSpec{
					Type:         monitorType,
					Name:         displayName,
					Description:  Marker(monitorType, name),
					Interval:     interval,
					DockerHostID: st.dockerHostID,
				}
				if monitorType == "http" {
					spec.URL = url
				} else {
					spec.DockerContainer = containerID
				}
				if eerr := st.API.EditMonitor(ctx, found.ID, spec); eerr != nil {
					failed++
					st.fail("update %s: %v", displayName, eerr)
					logging.LogError("sync", "Failed to update monitor for service",
						slog.String("service", displayName),
						slog.Int("instance_id", st.ID),
						slog.String("error", eerr.Error()),
					)
					emit(Progress{RunID: id, Source: "docker", Total: totalWork, Current: current,
						Status: "error", Message: fmt.Sprintf("Failed to update: %s on instance %d - %v", displayName, st.ID, eerr),
						Added: added, Updated: updated, Skipped: skipped, Failed: failed})
					continue
				}
				updated++
				if uerr := database.UpsertMonitor(&db.Monitor{
					Name:            displayName,
					ServiceName:     name,
					MonitorType:     monitorType,
					URL:             url,
					DockerContainer: containerID,
					KumaID:          found.ID,
					KumaInstanceID:  st.ID,
					CreatedAt:       time.Now(),
				}); uerr != nil {
					logging.LogWarn("sync", "Failed to record updated monitor",
						slog.String("service", displayName),
						slog.Int("instance_id", st.ID),
						slog.String("error", uerr.Error()),
					)
				}
				logging.LogInfo("sync", "Updated monitor for service",
					slog.String("service", displayName),
					slog.String("monitor_type", monitorType),
					slog.Int("instance_id", st.ID),
					slog.Int("updated", updated),
					slog.Int("skipped", skipped),
					slog.Int("failed", failed),
				)
				emit(Progress{RunID: id, Source: "docker", Total: totalWork, Current: current,
					Status: "updated", Message: fmt.Sprintf("Updated %s on instance %d", displayName, st.ID),
					Added: added, Updated: updated, Skipped: skipped, Failed: failed})
				continue
			}

			emit(Progress{RunID: id, Source: "docker", Total: totalWork, Current: current,
				Status: "adding", Message: fmt.Sprintf("Adding %s to instance %d...", displayName, st.ID),
				Added: added, Updated: updated, Skipped: skipped, Failed: failed})

			spec := kuma.MonitorSpec{
				Type:         monitorType,
				Name:         displayName,
				Description:  Marker(monitorType, name),
				Interval:     interval,
				Tags:         []string{SynapseTagName},
				DockerHostID: st.dockerHostID,
			}
			if monitorType == "http" {
				spec.URL = url
			} else {
				spec.DockerContainer = containerID
			}

			kumaID, aerr := st.API.AddMonitor(ctx, spec)
			if aerr != nil {
				failed++
				st.fail("add %s: %v", displayName, aerr)
				logging.LogError("sync", "Failed to add monitor for service",
					slog.String("service", displayName),
					slog.Int("instance_id", st.ID),
					slog.String("error", aerr.Error()),
				)
				emit(Progress{RunID: id, Source: "docker", Total: totalWork, Current: current,
					Status: "error", Message: fmt.Sprintf("Failed: %s on instance %d - %v", displayName, st.ID, aerr),
					Added: added, Updated: updated, Skipped: skipped, Failed: failed})
				continue
			}

			added++
			st.idx.Add(kuma.KumaMonitor{ID: kumaID, Name: displayName, Type: monitorType, URL: url, DockerContainer: containerID})
			applyDefaultKumaTags(database, st.ID, kumaID)
			logging.LogInfo("sync", "Added monitor for service",
				slog.String("service", displayName),
				slog.String("monitor_type", monitorType),
				slog.Int("instance_id", st.ID),
				slog.Int("added", added),
				slog.Int("updated", updated),
				slog.Int("skipped", skipped),
				slog.Int("failed", failed),
			)
			if uerr := database.UpsertMonitor(&db.Monitor{
				Name:            displayName,
				ServiceName:     name,
				MonitorType:     monitorType,
				URL:             url,
				DockerContainer: svc.ContainerName,
				KumaID:          kumaID,
				KumaInstanceID:  st.ID,
				CreatedAt:       time.Now(),
			}); uerr != nil {
				st.fail("record monitor %s: %v", displayName, uerr)
				logging.LogError("sync", "Failed to persist created monitor",
					slog.String("service", displayName),
					slog.Int("instance_id", st.ID),
					slog.String("error", uerr.Error()),
				)
			}
			emit(Progress{RunID: id, Source: "docker", Total: totalWork, Current: current,
				Status: "added", Message: fmt.Sprintf("Added %s to instance %d", displayName, st.ID),
				Added: added, Updated: updated, Skipped: skipped, Failed: failed})
		}
	}

	status, instanceErrors := summariseOutcome(states)
	errMsg := outcomeMessage(states, instanceErrors, failed)

	if ferr := database.FinishSyncRunWithUpdatedErrors(id, status, added, updated, skipped, failed, errMsg, instanceErrors); ferr != nil {
		logging.LogWarn("sync", "Failed to finish Docker sync run", slog.String("error", ferr.Error()))
	}

	run.Status = status
	run.FinishedAt = new(time.Now())
	run.Added = added
	run.Updated = updated
	run.Skipped = skipped
	run.Failed = failed
	run.ErrorMessage = errMsg
	run.InstanceErrors = instanceErrors

	logging.LogInfo("sync", "Docker sync complete",
		slog.String("status", status),
		slog.Int("added", added),
		slog.Int("updated", updated),
		slog.Int("skipped", skipped),
		slog.Int("failed", failed),
		slog.Int("instance_errors", len(instanceErrors)),
		slog.Duration("duration", time.Since(syncStart)),
	)

	emit(Progress{RunID: id, Source: "docker", Total: totalWork, Current: totalWork,
		Status: status, Message: "Docker sync complete",
		Added: added, Updated: updated, Skipped: skipped, Failed: failed})

	return run
}

func RunNPMSync(ctx context.Context, npmClients []npm.InstanceClient, instances []kuma.InstanceResult, database *db.DB, onProgress ProgressFn) db.SyncRun {
	_, span := tracer.Start(ctx, "RunNPMSync",
		trace.WithAttributes(attribute.Int("npm_instance_count", len(npmClients))),
	)
	defer span.End()

	emit := func(p Progress) {
		if onProgress != nil {
			onProgress(p)
		}
	}

	syncStart := time.Now()
	logging.LogInfo("sync", "Starting NPM sync",
		slog.Int("npm_instances", len(npmClients)),
		slog.Int("kuma_instances", len(instances)),
	)

	run := db.SyncRun{
		Source:    "npm",
		Status:    "running",
		StartedAt: time.Now(),
	}
	id, err := database.CreateSyncRun(&run)
	if err != nil {
		logging.LogError("sync", "Failed to create NPM sync run",
			slog.String("error", err.Error()),
		)
		return db.SyncRun{Source: "npm", Status: "error", ErrorMessage: err.Error()}
	}
	run.ID = id

	if len(instances) == 0 {
		msg := "no Kuma instances configured"
		database.FinishSyncRun(id, "error", 0, 0, 0, msg)
		run.Status = "error"
		run.ErrorMessage = msg
		return run
	}

	// Fan out across all NPM instances, merge with dedup.
	seen := make(map[string]bool)
	var entries []npm.ProxyEntry
	var npmErrs []error
	for _, nc := range npmClients {
		ncEntries, err := nc.Client.GetProxyHosts(ctx)
		if err != nil {
			logging.LogWarn("sync", "Failed to fetch proxy entries from NPM instance",
				slog.Int("instance_id", nc.InstanceID),
				slog.String("error", err.Error()),
			)
			npmErrs = append(npmErrs, fmt.Errorf("npm instance %d: %w", nc.InstanceID, err))
			continue
		}
		for _, e := range ncEntries {
			if seen[e.CNAME] {
				continue
			}
			seen[e.CNAME] = true
			e.SourceInstanceID = nc.InstanceID
			entries = append(entries, e)
		}
	}
	run.TotalServices = len(entries)
	logging.LogInfo("sync", "NPM sync loaded proxy entries",
		slog.Int("entry_count", len(entries)),
		slog.Int("npm_errors", len(npmErrs)),
	)

	if len(entries) == 0 {
		status := "completed"
		msg := ""
		if len(npmErrs) > 0 {
			// Every NPM read failed: this is not a clean "nothing to do" run.
			status = "failed"
			msg = errors.Join(npmErrs...).Error()
		}
		if ferr := database.FinishSyncRunWithErrors(id, status, 0, 0, 0, msg, nil); ferr != nil {
			logging.LogWarn("sync", "Failed to finish NPM sync run", slog.String("error", ferr.Error()))
		}
		run.Status = status
		run.FinishedAt = new(time.Now())
		run.ErrorMessage = msg
		emit(Progress{RunID: id, Source: "npm", Total: 0, Status: status, Message: "No NPM proxy hosts found"})
		return run
	}

	totalWork := len(entries) * len(instances)

	emit(Progress{RunID: id, Source: "npm", Total: totalWork, Status: "fetching_monitors", Message: "Fetching existing monitors..."})

	// Read each instance's monitors once and build the external-id index. A
	// failed or suspiciously empty read skips all writes for that instance.
	states := newInstanceStates(instances)
	expected := monitorCountByInstance(database)
	for _, st := range states {
		st.loadMonitors(ctx, expected[st.ID])
	}

	added := 0
	updated := 0
	skipped := 0
	failed := 0
	current := 0

	for _, entry := range entries {
		cname := entry.CNAME
		serviceName := entry.Container
		if serviceName == "" {
			// NPM's API does not expose a container name; fall back to the CNAME.
			serviceName = cname
		}
		eid := ExternalID{Type: "http", Service: cname}
		desiredURL := fmt.Sprintf("http://%s", cname)

		for _, st := range states {
			current++
			if !st.live() {
				continue
			}

			if found := st.idx.Find(eid, cname); found != nil {
				drift := syncMonitorDrift(*found, "http", desiredURL, "", 0)
				if len(drift) == 0 {
					skipped++
					if uerr := database.UpsertMonitor(&db.Monitor{
						Name:           cname,
						ServiceName:    serviceName,
						MonitorType:    "http",
						URL:            desiredURL,
						KumaID:         found.ID,
						KumaInstanceID: st.ID,
						CreatedAt:      time.Now(),
					}); uerr != nil {
						logging.LogWarn("sync", "Failed to record matched monitor",
							slog.String("cname", cname),
							slog.Int("instance_id", st.ID),
							slog.String("error", uerr.Error()),
						)
					}
					emit(Progress{RunID: id, Source: "npm", Total: totalWork, Current: current,
						Status: "skipping", Message: fmt.Sprintf("Skipping %s on instance %d (already exists)", cname, st.ID),
						Added: added, Updated: updated, Skipped: skipped, Failed: failed})
					continue
				}

				if eerr := st.API.EditMonitor(ctx, found.ID, kuma.MonitorSpec{
					Type:        "http",
					Name:        cname,
					URL:         desiredURL,
					Description: Marker("http", cname),
				}); eerr != nil {
					failed++
					st.fail("update %s: %v", cname, eerr)
					logging.LogError("sync", "Failed to update monitor for NPM entry",
						slog.String("cname", cname),
						slog.Int("instance_id", st.ID),
						slog.String("error", eerr.Error()),
					)
					emit(Progress{RunID: id, Source: "npm", Total: totalWork, Current: current,
						Status: "error", Message: fmt.Sprintf("Failed to update: %s on instance %d - %v", cname, st.ID, eerr),
						Added: added, Updated: updated, Skipped: skipped, Failed: failed})
					continue
				}
				updated++
				if uerr := database.UpsertMonitor(&db.Monitor{
					Name:           cname,
					ServiceName:    serviceName,
					MonitorType:    "http",
					URL:            desiredURL,
					KumaID:         found.ID,
					KumaInstanceID: st.ID,
					CreatedAt:      time.Now(),
				}); uerr != nil {
					logging.LogWarn("sync", "Failed to record updated monitor",
						slog.String("cname", cname),
						slog.Int("instance_id", st.ID),
						slog.String("error", uerr.Error()),
					)
				}
				logging.LogInfo("sync", "Updated monitor for NPM entry",
					slog.String("cname", cname),
					slog.Int("instance_id", st.ID),
					slog.Int("updated", updated),
					slog.Int("skipped", skipped),
					slog.Int("failed", failed),
				)
				emit(Progress{RunID: id, Source: "npm", Total: totalWork, Current: current,
					Status: "updated", Message: fmt.Sprintf("Updated %s on instance %d", cname, st.ID),
					Added: added, Updated: updated, Skipped: skipped, Failed: failed})
				continue
			}

			emit(Progress{RunID: id, Source: "npm", Total: totalWork, Current: current,
				Status: "adding", Message: fmt.Sprintf("Adding %s to instance %d...", cname, st.ID),
				Added: added, Updated: updated, Skipped: skipped, Failed: failed})

			kumaID, aerr := st.API.AddMonitor(ctx, kuma.MonitorSpec{
				Type:        "http",
				Name:        cname,
				URL:         desiredURL,
				Description: Marker("http", cname),
				Tags:        []string{SynapseTagName},
			})
			if aerr != nil {
				failed++
				st.fail("add %s: %v", cname, aerr)
				logging.LogError("sync", "Failed to add monitor for NPM entry",
					slog.String("cname", cname),
					slog.Int("instance_id", st.ID),
					slog.String("error", aerr.Error()),
				)
				emit(Progress{RunID: id, Source: "npm", Total: totalWork, Current: current,
					Status: "error", Message: fmt.Sprintf("Failed: %s on instance %d - %v", cname, st.ID, aerr),
					Added: added, Updated: updated, Skipped: skipped, Failed: failed})
				continue
			}

			added++
			st.idx.Add(kuma.KumaMonitor{ID: kumaID, Name: cname, Type: "http", URL: desiredURL})
			applyDefaultKumaTags(database, st.ID, kumaID)
			logging.LogInfo("sync", "Added monitor for NPM entry",
				slog.String("cname", cname),
				slog.Int("instance_id", st.ID),
				slog.Int("added", added),
				slog.Int("updated", updated),
				slog.Int("skipped", skipped),
				slog.Int("failed", failed),
			)
			if uerr := database.UpsertMonitor(&db.Monitor{
				Name:           cname,
				ServiceName:    serviceName,
				MonitorType:    "http",
				URL:            desiredURL,
				KumaID:         kumaID,
				KumaInstanceID: st.ID,
				CreatedAt:      time.Now(),
			}); uerr != nil {
				st.fail("record monitor %s: %v", cname, uerr)
				logging.LogError("sync", "Failed to persist created monitor",
					slog.String("cname", cname),
					slog.Int("instance_id", st.ID),
					slog.String("error", uerr.Error()),
				)
			}
			emit(Progress{RunID: id, Source: "npm", Total: totalWork, Current: current,
				Status: "added", Message: fmt.Sprintf("Added %s to instance %d", cname, st.ID),
				Added: added, Updated: updated, Skipped: skipped, Failed: failed})
		}
	}

	status, instanceErrors := summariseOutcome(states)
	if len(npmErrs) > 0 && status == "completed" {
		// Some NPM instances failed to read: the run did not fully succeed.
		status = "completed_with_errors"
	}
	errMsg := outcomeMessage(states, instanceErrors, failed)
	if len(npmErrs) > 0 {
		npmMsg := errors.Join(npmErrs...).Error()
		if errMsg == "" {
			errMsg = npmMsg
		} else {
			errMsg += "; " + npmMsg
		}
	}

	if ferr := database.FinishSyncRunWithUpdatedErrors(id, status, added, updated, skipped, failed, errMsg, instanceErrors); ferr != nil {
		logging.LogWarn("sync", "Failed to finish NPM sync run", slog.String("error", ferr.Error()))
	}

	run.Status = status
	run.FinishedAt = new(time.Now())
	run.Added = added
	run.Updated = updated
	run.Skipped = skipped
	run.Failed = failed
	run.ErrorMessage = errMsg
	run.InstanceErrors = instanceErrors

	logging.LogInfo("sync", "NPM sync complete",
		slog.String("status", status),
		slog.Int("added", added),
		slog.Int("updated", updated),
		slog.Int("skipped", skipped),
		slog.Int("failed", failed),
		slog.Int("instance_errors", len(instanceErrors)),
		slog.Duration("duration", time.Since(syncStart)),
	)

	emit(Progress{RunID: id, Source: "npm", Total: totalWork, Current: totalWork,
		Status: status, Message: "NPM sync complete",
		Added: added, Updated: updated, Skipped: skipped, Failed: failed})

	return run
}

// monitorCountByInstance returns how many monitors the database currently
// records per Kuma instance. Used to tell a genuine empty instance (first
// sync) from a partial/failed read that must not be treated as a clean slate.
func monitorCountByInstance(database *db.DB) map[int]int {
	out := map[int]int{}
	monitors, err := database.GetMonitors()
	if err != nil {
		return out
	}
	for _, m := range monitors {
		if m.KumaInstanceID > 0 {
			out[m.KumaInstanceID]++
		}
	}
	return out
}

//go:fix inline
func timePtr(t time.Time) *time.Time {
	return new(t)
}
