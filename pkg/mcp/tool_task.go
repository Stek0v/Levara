package mcp

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/stek0v/levara/pkg/access"
	"github.com/stek0v/levara/pkg/memoryindex"
)

const (
	taskDefaultBootstrapTokens = 600
	taskMaxLeaseSeconds        = 3600
)

var absoluteDateRE = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}\b`)

func stringArg(args map[string]any, key string) string {
	v, _ := args[key].(string)
	return strings.TrimSpace(v)
}

func intArg(args map[string]any, key string, fallback int) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	default:
		return fallback
	}
}

func boolArg(args map[string]any, key string, fallback bool) bool {
	v, ok := args[key].(bool)
	if !ok {
		return fallback
	}
	return v
}

func stringSliceArg(args map[string]any, key string) []string {
	raw, ok := args[key].([]any)
	if !ok {
		if values, ok := args[key].([]string); ok {
			return values
		}
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, value := range raw {
		if s, ok := value.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func jsonArg(args map[string]any, key string, fallback any) string {
	v, ok := args[key]
	if !ok {
		v = fallback
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func taskOwner(ctx context.Context) string { return extractOwnerID(ctx) }

func taskActor(ctx context.Context, args map[string]any) string {
	if actor := stringArg(args, "actor_id"); actor != "" {
		return actor
	}
	if owner := taskOwner(ctx); owner != "" {
		return owner
	}
	return "anonymous"
}

func taskEvent(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, rewrite func(string) string, taskID, actor, eventType string, payload any) error {
	b, _ := json.Marshal(payload)
	_, err := exec.ExecContext(ctx, rewrite(`INSERT INTO task_events(id,task_id,actor_id,event_type,payload_json,created_at)
		VALUES($1,$2,$3,$4,$5,$6)`), uuid.NewString(), taskID, actor, eventType, string(b), time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// lookupTaskByIdempotency returns the existing task payload for an
// (owner, collection, idempotency_key) triple, or ok=false when absent.
// Used so idempotent reopen works without resending definition_of_done
// (finding M1, 2026-09-03 review).
func lookupTaskByIdempotency(ctx context.Context, deps Deps, owner, collection, idempotency string) (ToolResult, bool, error) {
	var taskID, status, room string
	var version int
	err := deps.DB().QueryRowContext(ctx, deps.Q(`SELECT id,status,version,room FROM tasks
		WHERE owner_id=$1 AND collection_name=$2 AND idempotency_key=$3`), owner, collection, idempotency).
		Scan(&taskID, &status, &version, &room)
	if err == sql.ErrNoRows {
		return ToolResult{}, false, nil
	}
	if err != nil {
		return ToolResult{}, false, err
	}
	return jsonResult(map[string]any{"task_id": taskID, "status": status, "version": version, "collection": collection, "room": room, "reopened": true}), true, nil
}

// ToolTaskOpen creates a task once per owner/collection/idempotency key.
func ToolTaskOpen(ctx context.Context, deps Deps, args map[string]any) ToolResult {
	collection, room, objective := stringArg(args, "collection"), stringArg(args, "room"), stringArg(args, "objective")
	idempotency := stringArg(args, "idempotency_key")
	if collection == "" || room == "" || objective == "" || idempotency == "" {
		return toolError("'collection', 'room', 'objective', and 'idempotency_key' required")
	}
	if deps.DB() == nil {
		return toolError("database not configured")
	}
	owner := taskOwner(ctx)
	// Idempotent reopen takes precedence over schema validation (finding M1,
	// 2026-09-03 review): a task created before strict DoD validation — or by
	// a client that no longer carries the full DoD payload — must still be
	// reopenable by (owner, collection, idempotency_key) without resending
	// definition_of_done.
	if existing, ok, lookupErr := lookupTaskByIdempotency(ctx, deps, owner, collection, idempotency); lookupErr == nil && ok {
		return existing
	}
	criteria, ok := args["definition_of_done"].([]any)
	if !ok || len(criteria) == 0 {
		return toolError("definition_of_done must contain at least one criterion")
	}
	criterionIDs := make(map[string]bool, len(criteria))
	for i, raw := range criteria {
		item, ok := raw.(map[string]any)
		if !ok {
			return toolError(fmt.Sprintf("definition_of_done[%d] must be an object", i))
		}
		criterionID, description := stringArg(item, "criterion_id"), stringArg(item, "description")
		if criterionID == "" || description == "" {
			return toolError(fmt.Sprintf("definition_of_done[%d] requires criterion_id and description", i))
		}
		if criterionIDs[criterionID] {
			return toolError("duplicate criterion_id: " + criterionID)
		}
		criterionIDs[criterionID] = true
	}
	risk := stringArg(args, "risk_level")
	if risk == "" {
		risk = "medium"
	}
	if risk != "low" && risk != "medium" && risk != "high" {
		return toolError("risk_level must be low, medium, or high")
	}
	db := deps.DB()
	now, taskID := time.Now().UTC().Format(time.RFC3339Nano), uuid.NewString()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return toolError(err.Error())
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, deps.Q(`INSERT INTO tasks
		(id,idempotency_key,owner_id,collection_name,room,objective,authority_json,risk_level,status,version,created_at,updated_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,'draft',1,$9,$10)
		ON CONFLICT(owner_id,collection_name,idempotency_key) DO NOTHING`),
		taskID, idempotency, owner, collection, room, objective, jsonArg(args, "authority", map[string]any{}), risk, now, now)
	if err != nil {
		return toolError(err.Error())
	}
	var status string
	var version int
	err = tx.QueryRowContext(ctx, deps.Q(`SELECT id,status,version FROM tasks
		WHERE owner_id=$1 AND collection_name=$2 AND idempotency_key=$3`), owner, collection, idempotency).
		Scan(&taskID, &status, &version)
	if err != nil {
		return toolError(err.Error())
	}
	var criterionCount int
	_ = tx.QueryRowContext(ctx, deps.Q(`SELECT COUNT(*) FROM task_criteria WHERE task_id=$1`), taskID).Scan(&criterionCount)
	if criterionCount == 0 {
		for _, raw := range criteria {
			item := raw.(map[string]any)
			criterionID, description := stringArg(item, "criterion_id"), stringArg(item, "description")
			_, err = tx.ExecContext(ctx, deps.Q(`INSERT INTO task_criteria
				(id,task_id,description,required,verification_json,created_at) VALUES($1,$2,$3,$4,$5,$6)`),
				criterionID, taskID, description, boolArg(item, "required", true), jsonArg(item, "verification", map[string]any{}), now)
			if err != nil {
				return toolError(err.Error())
			}
		}
		status = "planned"
		_, _ = tx.ExecContext(ctx, deps.Q(`UPDATE tasks SET status='planned',version=version+1,updated_at=$1 WHERE id=$2`), now, taskID)
		version++
		_ = taskEvent(ctx, tx, deps.Q, taskID, taskActor(ctx, args), "task_opened", map[string]any{"objective": objective, "risk_level": risk})
	}
	if err := tx.Commit(); err != nil {
		return toolError(err.Error())
	}
	return jsonResult(map[string]any{"task_id": taskID, "status": status, "version": version, "collection": collection, "room": room})
}

// ToolTaskPlan replaces only pending plan rows and protects active history.
func ToolTaskPlan(ctx context.Context, deps Deps, args map[string]any) ToolResult {
	taskID := stringArg(args, "task_id")
	baseVersion := intArg(args, "base_version", 0)
	steps, ok := args["steps"].([]any)
	if taskID == "" || baseVersion < 1 || !ok || len(steps) == 0 {
		return toolError("'task_id', positive 'base_version', and non-empty 'steps' required")
	}
	db := deps.DB()
	if db == nil {
		return toolError("database not configured")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return toolError(err.Error())
	}
	defer tx.Rollback()
	owner := taskOwner(ctx)
	var current int
	var status, authorityJSON string
	if err := tx.QueryRowContext(ctx, deps.Q(`SELECT status,version,authority_json FROM tasks WHERE id=$1 AND (owner_id=$2 OR owner_id='')`), taskID, owner).Scan(&status, &current, &authorityJSON); err != nil {
		return toolError("task not found")
	}
	if status == "completed" {
		return toolError("completed task is immutable")
	}
	if current != baseVersion {
		return toolError(fmt.Sprintf("version conflict: current=%d", current))
	}
	var protected int
	_ = tx.QueryRowContext(ctx, deps.Q(`SELECT COUNT(*) FROM task_steps WHERE task_id=$1 AND status<>'pending'`), taskID).Scan(&protected)
	if protected > 0 {
		return toolError("cannot replace plan after a step has started")
	}
	_, _ = tx.ExecContext(ctx, deps.Q(`DELETE FROM task_steps WHERE task_id=$1`), taskID)
	ids := map[string]bool{}
	dependencyGraph := map[string][]string{}
	for i, raw := range steps {
		item, ok := raw.(map[string]any)
		if !ok {
			return toolError(fmt.Sprintf("steps[%d] must be an object", i))
		}
		id := stringArg(item, "step_id")
		if id == "" {
			id = uuid.NewString()
		}
		if ids[id] {
			return toolError("duplicate step_id: " + id)
		}
		ids[id] = true
		item["step_id"] = id
	}
	for _, raw := range steps {
		item := raw.(map[string]any)
		id := stringArg(item, "step_id")
		dependencyGraph[id] = stringSliceArg(item, "dependencies")
		for _, dep := range dependencyGraph[id] {
			if !ids[dep] || dep == id {
				return toolError(fmt.Sprintf("invalid dependency %q for step %q", dep, id))
			}
		}
	}
	if hasDependencyCycle(dependencyGraph) {
		return toolError("step dependencies must form an acyclic graph")
	}
	var policy workerTaskPolicy
	if err := json.Unmarshal([]byte(authorityJSON), &policy); err != nil {
		return toolError("invalid task authority")
	}
	for i, raw := range steps {
		item := raw.(map[string]any)
		id, description := stringArg(item, "step_id"), stringArg(item, "description")
		if description == "" {
			return toolError(fmt.Sprintf("steps[%d].description required", i))
		}
		actionJSON := "{}"
		if action, present := item["action"]; present {
			data, err := json.Marshal(action)
			if err != nil {
				return toolError("invalid action")
			}
			if _, err = parseTaskAction(data); err != nil {
				return toolError(err.Error())
			}
			actionJSON = string(data)
		} else if policy.AutoRun {
			return toolError("auto_run steps require an action")
		}
		if policy.AutoRun && len(stringSliceArg(item, "criterion_ids")) == 0 {
			return toolError("auto_run steps require criterion_ids")
		}
		for _, criterion := range stringSliceArg(item, "criterion_ids") {
			var found int
			if err := tx.QueryRowContext(ctx, deps.Q(`SELECT COUNT(*) FROM task_criteria WHERE task_id=$1 AND id=$2`), taskID, criterion).Scan(&found); err != nil || found != 1 {
				return toolError("unknown criterion_id: " + criterion)
			}
		}
		_, err = tx.ExecContext(ctx, deps.Q(`INSERT INTO task_steps
			(id,task_id,description,status,required,dependencies_json,criterion_ids_json,action_json,attempts,position,created_at,updated_at)
			VALUES($1,$2,$3,'pending',$4,$5,$6,$7,0,$8,$9,$10)`), id, taskID, description,
			boolArg(item, "required", true), jsonArg(item, "dependencies", []string{}), jsonArg(item, "criterion_ids", []string{}), actionJSON,
			i, time.Now().UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			return toolError(err.Error())
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, deps.Q(`UPDATE tasks SET status='planned',version=version+1,updated_at=$1 WHERE id=$2 AND version=$3`), now, taskID, baseVersion)
	if err != nil {
		return toolError(err.Error())
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return toolError("version conflict")
	}
	_ = taskEvent(ctx, tx, deps.Q, taskID, taskActor(ctx, args), "plan_updated", map[string]any{"steps": len(steps)})
	if err := tx.Commit(); err != nil {
		return toolError(err.Error())
	}
	return jsonResult(map[string]any{"ok": true, "task_id": taskID, "status": "planned", "version": baseVersion + 1, "steps": len(steps)})
}

func hasDependencyCycle(graph map[string][]string) bool {
	const (
		visiting = 1
		visited  = 2
	)
	state := make(map[string]int, len(graph))
	var visit func(string) bool
	visit = func(node string) bool {
		if state[node] == visiting {
			return true
		}
		if state[node] == visited {
			return false
		}
		state[node] = visiting
		for _, dependency := range graph[node] {
			if visit(dependency) {
				return true
			}
		}
		state[node] = visited
		return false
	}
	for node := range graph {
		if visit(node) {
			return true
		}
	}
	return false
}

// ToolTaskStep performs atomic lease and step-state transitions.
func ToolTaskStep(ctx context.Context, deps Deps, args map[string]any) ToolResult {
	taskID, stepID, action := stringArg(args, "task_id"), stringArg(args, "step_id"), stringArg(args, "action")
	baseVersion, actor := intArg(args, "base_version", 0), taskActor(ctx, args)
	if taskID == "" || stepID == "" || baseVersion < 1 {
		return toolError("'task_id', 'step_id', and positive 'base_version' required")
	}
	validActions := map[string]bool{"claim": true, "renew": true, "release": true, "pass": true, "fail": true}
	if !validActions[action] {
		return toolError("action must be claim, renew, release, pass, or fail")
	}
	db := deps.DB()
	if db == nil {
		return toolError("database not configured")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return toolError(err.Error())
	}
	defer tx.Rollback()
	var version int
	var taskStatus string
	if err := tx.QueryRowContext(ctx, deps.Q(`SELECT status,version FROM tasks WHERE id=$1 AND (owner_id=$2 OR owner_id='')`), taskID, taskOwner(ctx)).Scan(&taskStatus, &version); err != nil {
		return toolError("task not found")
	}
	if taskStatus == "completed" {
		return toolError("completed task is immutable")
	}
	if version != baseVersion {
		return toolError(fmt.Sprintf("version conflict: current=%d", version))
	}
	now := time.Now().UTC()
	// A legacy expiry cleanup may have left an active step without a lease.
	// Reclaim only when no live lease exists, preserving the task/step scope.
	if action == "claim" {
		_, err = tx.ExecContext(ctx, deps.Q(`UPDATE task_steps SET status='pending',updated_at=$1
			WHERE task_id=$2 AND id=$3 AND status='active' AND NOT EXISTS (
				SELECT 1 FROM task_leases l WHERE l.task_id=$4 AND l.step_id=$5 AND l.expires_at>$6
			)`), now.Format(time.RFC3339Nano), taskID, stepID, taskID, stepID, now.Format(time.RFC3339Nano))
		if err != nil {
			return toolError(err.Error())
		}
	}
	if _, err := tx.ExecContext(ctx, deps.Q(`DELETE FROM task_leases WHERE task_id=$1 AND step_id=$2 AND expires_at<=$3`), taskID, stepID, now.Format(time.RFC3339Nano)); err != nil {
		return toolError(err.Error())
	}
	var stepStatus, depsJSON string
	if err := tx.QueryRowContext(ctx, deps.Q(`SELECT status,dependencies_json FROM task_steps WHERE id=$1 AND task_id=$2`), stepID, taskID).Scan(&stepStatus, &depsJSON); err != nil {
		return toolError("step not found")
	}
	leaseSeconds := intArg(args, "lease_seconds", 900)
	if leaseSeconds < 30 {
		leaseSeconds = 30
	}
	if leaseSeconds > taskMaxLeaseSeconds {
		leaseSeconds = taskMaxLeaseSeconds
	}
	switch action {
	case "claim":
		if stepStatus != "pending" && stepStatus != "failed" {
			return toolError("only pending or failed steps can be claimed")
		}
		var dependencies []string
		_ = json.Unmarshal([]byte(depsJSON), &dependencies)
		for _, dep := range dependencies {
			var status string
			if err := tx.QueryRowContext(ctx, deps.Q(`SELECT status FROM task_steps WHERE id=$1 AND task_id=$2`), dep, taskID).Scan(&status); err != nil || status != "passed" {
				return toolError("dependency not passed: " + dep)
			}
		}
		res, err := tx.ExecContext(ctx, deps.Q(`INSERT INTO task_leases(step_id,task_id,actor_id,expires_at,created_at)
			VALUES($1,$2,$3,$4,$5) ON CONFLICT(task_id,step_id) DO NOTHING`), stepID, taskID, actor, now.Add(time.Duration(leaseSeconds)*time.Second).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
		if err != nil {
			return toolError(err.Error())
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return toolError("step already leased")
		}
		_, err = tx.ExecContext(ctx, deps.Q(`UPDATE task_steps SET status='active',attempts=attempts+1,updated_at=$1 WHERE id=$2 AND task_id=$3`), now.Format(time.RFC3339Nano), stepID, taskID)
		if err != nil {
			return toolError(err.Error())
		}
	case "renew":
		res, err := tx.ExecContext(ctx, deps.Q(`UPDATE task_leases SET expires_at=$1 WHERE task_id=$2 AND step_id=$3 AND actor_id=$4`), now.Add(time.Duration(leaseSeconds)*time.Second).Format(time.RFC3339Nano), taskID, stepID, actor)
		if err != nil {
			return toolError(err.Error())
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return toolError("active lease not owned by actor")
		}
	case "release", "pass", "fail":
		res, err := tx.ExecContext(ctx, deps.Q(`DELETE FROM task_leases WHERE task_id=$1 AND step_id=$2 AND actor_id=$3`), taskID, stepID, actor)
		if err != nil {
			return toolError(err.Error())
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return toolError("active lease not owned by actor")
		}
		status := map[string]string{"release": "pending", "pass": "passed", "fail": "failed"}[action]
		_, err = tx.ExecContext(ctx, deps.Q(`UPDATE task_steps SET status=$1,updated_at=$2 WHERE id=$3 AND task_id=$4`), status, now.Format(time.RFC3339Nano), stepID, taskID)
		if err != nil {
			return toolError(err.Error())
		}
	}
	res, err := tx.ExecContext(ctx, deps.Q(`UPDATE tasks SET status='running',version=version+1,updated_at=$1 WHERE id=$2 AND version=$3`), now.Format(time.RFC3339Nano), taskID, baseVersion)
	if err != nil {
		return toolError(err.Error())
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return toolError("version conflict")
	}
	_ = taskEvent(ctx, tx, deps.Q, taskID, actor, "step_"+action, map[string]any{"step_id": stepID})
	if err := tx.Commit(); err != nil {
		return toolError(err.Error())
	}
	return jsonResult(map[string]any{"ok": true, "task_id": taskID, "step_id": stepID, "action": action, "version": baseVersion + 1})
}

// taskRequestDigest binds an idempotency key to the applied request, excluding
// base_version so an exact request can replay after its version has advanced.
func taskRequestDigest(ctx context.Context, args map[string]any, receipt bool, exitCode any) (string, error) {
	payload := map[string]any{
		"task_id": stringArg(args, "task_id"), "owner_id": taskOwner(ctx),
		"actor_id": taskActor(ctx, args), "step_id": stringArg(args, "step_id"),
		"workspace_revision": stringArg(args, "workspace_revision"),
	}
	if receipt {
		payload["receipt_type"] = stringArg(args, "receipt_type")
		payload["status"] = stringArg(args, "status")
		payload["criterion_ids"] = stringSliceArg(args, "criterion_ids")
		payload["observation"] = stringArg(args, "observation")
		payload["exit_code"] = exitCode
		payload["evidence_uri"] = stringArg(args, "evidence_uri")
		payload["artifact_digest"] = stringArg(args, "artifact_digest")
		payload["metadata"] = json.RawMessage(jsonArg(args, "metadata", map[string]any{}))
	} else {
		payload["summary"] = stringArg(args, "summary")
		payload["verified"] = json.RawMessage(jsonArg(args, "verified", []string{}))
		payload["failed"] = json.RawMessage(jsonArg(args, "failed", []string{}))
		payload["next_action"] = stringArg(args, "next_action")
		resolved := stringSliceArg(args, "resolved_blocker_ids")
		if resolved == nil {
			resolved = []string{}
		}
		payload["resolved_blocker_ids"] = resolved
		if blocker, ok := args["blocker"].(map[string]any); ok && stringArg(blocker, "reason") != "" {
			payload["blocker"] = map[string]any{"reason": stringArg(blocker, "reason"), "required_decision": stringArg(blocker, "required_decision")}
		}
		candidates := []any{}
		if rawCandidates, ok := args["memory_candidates"].([]any); ok {
			for i, raw := range rawCandidates {
				candidate, ok := raw.(map[string]any)
				if !ok {
					return "", fmt.Errorf("memory_candidates[%d] must be an object", i)
				}
				key, value, room, hall := stringArg(candidate, "key"), stringArg(candidate, "value"), stringArg(candidate, "room"), stringArg(candidate, "hall")
				if key == "" || value == "" || room == "" || !IsValidHall(hall) {
					return "", fmt.Errorf("memory_candidates[%d] requires key, value, room, and valid hall", i)
				}
				candidates = append(candidates, map[string]any{"key": key, "value": value, "room": room, "hall": hall,
					"evidence_receipt_ids": json.RawMessage(jsonArg(candidate, "evidence_receipt_ids", []string{}))})
			}
		}
		payload["memory_candidates"] = candidates
	}
	// Decode then encode embedded JSON so object key ordering and whitespace do
	// not change identity. UseNumber preserves exact JSON numbers without float loss.
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("invalid task idempotency payload: %w", err)
	}
	decoder := json.NewDecoder(strings.NewReader(string(encoded)))
	decoder.UseNumber()
	var normalized any
	if err := decoder.Decode(&normalized); err != nil {
		return "", err
	}
	encoded, err = json.Marshal(normalized)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return fmt.Sprintf("%x", digest), nil
}

func checkTaskRequestDigest(stored, requested string) error {
	if stored == "" {
		return errors.New("idempotency payload unverifiable for legacy record")
	}
	if stored != requested {
		return errors.New("idempotency payload conflict")
	}
	return nil
}

// ToolTaskReceipt records immutable verification evidence.
func ToolTaskReceipt(ctx context.Context, deps Deps, args map[string]any) ToolResult {
	if deps.DB() == nil {
		return toolError("database not configured")
	}
	taskID, idem := stringArg(args, "task_id"), stringArg(args, "idempotency_key")
	receiptType, status := stringArg(args, "receipt_type"), stringArg(args, "status")
	baseVersion := intArg(args, "base_version", 0)
	validTypes := map[string]bool{"command": true, "artifact": true, "source": true, "observation": true, "reviewer": true}
	if taskID == "" || idem == "" || baseVersion < 1 || !validTypes[receiptType] || (status != "pass" && status != "fail") {
		return toolError("task_id, idempotency_key, base_version, valid receipt_type, and pass|fail status required")
	}
	criteria := stringSliceArg(args, "criterion_ids")
	if len(criteria) == 0 {
		return toolError("criterion_ids must not be empty")
	}
	revision := stringArg(args, "workspace_revision")
	if (receiptType == "command" || receiptType == "artifact" || receiptType == "reviewer") && revision == "" {
		return toolError("workspace_revision required for command, artifact, and reviewer receipts")
	}
	if receiptType == "artifact" && (stringArg(args, "evidence_uri") == "" || stringArg(args, "artifact_digest") == "") {
		return toolError("artifact receipts require evidence_uri and artifact_digest")
	}
	var exitCode any
	if raw, exists := args["exit_code"]; exists {
		// Keep both dialects within PostgreSQL's INTEGER range. Never coerce null,
		// strings, fractions, or out-of-range values into a successful zero.
		switch value := raw.(type) {
		case int:
			if int64(value) < -2147483648 || int64(value) > 2147483647 {
				return toolError("exit_code must be a signed 32-bit integer")
			}
			exitCode = value
		case float64:
			if value < -2147483648 || value > 2147483647 || value != float64(int32(value)) {
				return toolError("exit_code must be a signed 32-bit integer")
			}
			exitCode = int32(value)
		default:
			return toolError("exit_code must be a signed 32-bit integer")
		}
	}
	// Keep the idempotency digest bound to the exact original request, including
	// legacy absolute URIs. Store the portable reference for future validation.
	evidenceURI := stringArg(args, "evidence_uri")
	if resolver, ok := deps.(interface{ PortableEvidenceURI(string) string }); ok && stringArg(args, "artifact_digest") != "" {
		evidenceURI = resolver.PortableEvidenceURI(evidenceURI)
	}
	requestDigest, err := taskRequestDigest(ctx, args, true, exitCode)
	if err != nil {
		return toolError(err.Error())
	}
	db := deps.DB()
	if db == nil {
		return toolError("database not configured")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return toolError(err.Error())
	}
	defer tx.Rollback()
	if stepID := stringArg(args, "step_id"); stepID != "" {
		res, err := tx.ExecContext(ctx, deps.Q(`UPDATE task_leases SET actor_id=actor_id WHERE task_id=$1 AND step_id=$2 AND actor_id=$3 AND expires_at>$4`), taskID, stepID, taskActor(ctx, args), time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			return toolError(err.Error())
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return toolError("execution receipt requires the live step lease")
		}
	}
	var current int
	var currentStatus string
	if err := tx.QueryRowContext(ctx, deps.Q(`SELECT status,version FROM tasks WHERE id=$1 AND (owner_id=$2 OR owner_id='')`), taskID, taskOwner(ctx)).Scan(&currentStatus, &current); err != nil {
		return toolError("task not found")
	}
	if currentStatus == "completed" {
		return toolError("completed task is immutable")
	}
	var existingReceiptID, storedDigest string
	lookupErr := tx.QueryRowContext(ctx, deps.Q(`SELECT id,request_digest FROM task_receipts WHERE task_id=$1 AND idempotency_key=$2`), taskID, idem).Scan(&existingReceiptID, &storedDigest)
	if lookupErr == nil {
		if err := checkTaskRequestDigest(storedDigest, requestDigest); err != nil {
			return toolError(err.Error())
		}
		if err := tx.Commit(); err != nil {
			return toolError(err.Error())
		}
		return jsonResult(map[string]any{"ok": true, "task_id": taskID, "receipt_id": existingReceiptID, "version": current, "idempotent_replay": true})
	}
	if !errors.Is(lookupErr, sql.ErrNoRows) {
		return toolError(lookupErr.Error())
	}
	if current != baseVersion {
		return toolError(fmt.Sprintf("version conflict: current=%d", current))
	}
	if execution := TaskExecutionFromContext(ctx); execution != nil {
		if taskID != execution.TaskID || stringArg(args, "step_id") != execution.StepID || taskActor(ctx, args) != execution.ActorID || taskOwner(ctx) != execution.OwnerID {
			return toolError("execution receipt identity mismatch")
		}
		var actionJSON, authorityJSON string
		var attempt int
		if err := tx.QueryRowContext(ctx, deps.Q(`SELECT s.action_json,t.authority_json,s.attempts FROM tasks t JOIN task_steps s ON s.task_id=t.id WHERE t.id=$1 AND s.id=$2 AND t.owner_id=$3 AND t.status='running' AND s.status='active'`), taskID, execution.StepID, execution.OwnerID).Scan(&actionJSON, &authorityJSON, &attempt); err != nil || actionJSON != execution.actionJSON || authorityJSON != execution.AuthorityJSON || attempt != execution.Attempt {
			return toolError("execution receipt authority changed")
		}
	}
	for _, criterionID := range criteria {
		var count int
		_ = tx.QueryRowContext(ctx, deps.Q(`SELECT COUNT(*) FROM task_criteria WHERE task_id=$1 AND id=$2`), taskID, criterionID).Scan(&count)
		if count != 1 {
			return toolError("unknown criterion_id: " + criterionID)
		}
	}
	if stepID := stringArg(args, "step_id"); stepID != "" {
		var live int
		if err := tx.QueryRowContext(ctx, deps.Q(`SELECT COUNT(*) FROM task_leases l JOIN task_steps s ON s.task_id=l.task_id AND s.id=l.step_id WHERE l.task_id=$1 AND l.step_id=$2 AND l.actor_id=$3 AND l.expires_at>$4 AND s.status='active'`), taskID, stepID, taskActor(ctx, args), time.Now().UTC().Format(time.RFC3339Nano)).Scan(&live); err != nil || live != 1 {
			return toolError("execution receipt lease expired")
		}
	}
	now, receiptID := time.Now().UTC().Format(time.RFC3339Nano), uuid.NewString()
	criteriaJSON, _ := json.Marshal(criteria)
	insertResult, err := tx.ExecContext(ctx, deps.Q(`INSERT INTO task_receipts
		(id,task_id,idempotency_key,owner_id,receipt_type,status,criterion_ids_json,observation,exit_code,
		 evidence_uri,artifact_digest,workspace_revision,metadata_json,created_at,request_digest)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
		ON CONFLICT(task_id,idempotency_key) DO NOTHING`), receiptID, taskID, idem, taskOwner(ctx), receiptType, status,
		string(criteriaJSON), stringArg(args, "observation"), exitCode, evidenceURI,
		stringArg(args, "artifact_digest"), revision, jsonArg(args, "metadata", map[string]any{}), now, requestDigest)
	if err != nil {
		return toolError(err.Error())
	}
	if err := tx.QueryRowContext(ctx, deps.Q(`SELECT id,request_digest FROM task_receipts WHERE task_id=$1 AND idempotency_key=$2`), taskID, idem).Scan(&receiptID, &storedDigest); err != nil {
		return toolError(err.Error())
	}
	if err := checkTaskRequestDigest(storedDigest, requestDigest); err != nil {
		return toolError(err.Error())
	}
	if inserted, _ := insertResult.RowsAffected(); inserted == 0 {
		// Lost the idempotency race: another transaction inserted the same
		// key and already bumped the version. Re-read the current version
		// instead of echoing the caller's stale baseVersion (finding M19,
		// 2026-09-03 review).
		var currentVersion int
		if err := tx.QueryRowContext(ctx, deps.Q(`SELECT version FROM tasks WHERE id=$1`), taskID).Scan(&currentVersion); err != nil {
			return toolError(err.Error())
		}
		if err := tx.Commit(); err != nil {
			return toolError(err.Error())
		}
		return jsonResult(map[string]any{"ok": true, "task_id": taskID, "receipt_id": receiptID, "version": currentVersion, "idempotent_replay": true})
	}
	res, err := tx.ExecContext(ctx, deps.Q(`UPDATE tasks SET current_workspace_revision=CASE WHEN $1<>'' THEN $2 ELSE current_workspace_revision END,
		version=version+1,updated_at=$3 WHERE id=$4 AND version=$5`), revision, revision, now, taskID, baseVersion)
	if err != nil {
		return toolError(err.Error())
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return toolError("version conflict")
	}
	_ = taskEvent(ctx, tx, deps.Q, taskID, taskActor(ctx, args), "receipt_recorded", map[string]any{"receipt_id": receiptID, "type": receiptType, "status": status})
	if err := tx.Commit(); err != nil {
		return toolError(err.Error())
	}
	return jsonResult(map[string]any{"ok": true, "task_id": taskID, "receipt_id": receiptID, "version": baseVersion + 1})
}

// ToolTaskCheckpoint stores compact recovery state, blockers, and memory candidates.
func ToolTaskCheckpoint(ctx context.Context, deps Deps, args map[string]any) ToolResult {
	taskID, idem, summary := stringArg(args, "task_id"), stringArg(args, "idempotency_key"), stringArg(args, "summary")
	baseVersion := intArg(args, "base_version", 0)
	if taskID == "" || idem == "" || summary == "" || baseVersion < 1 {
		return toolError("task_id, idempotency_key, summary, and positive base_version required")
	}
	requestDigest, err := taskRequestDigest(ctx, args, false, nil)
	if err != nil {
		return toolError(err.Error())
	}
	db := deps.DB()
	if db == nil {
		return toolError("database not configured")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return toolError(err.Error())
	}
	defer tx.Rollback()
	var current int
	var currentStatus string
	if err := tx.QueryRowContext(ctx, deps.Q(`SELECT status,version FROM tasks WHERE id=$1 AND (owner_id=$2 OR owner_id='')`), taskID, taskOwner(ctx)).Scan(&currentStatus, &current); err != nil {
		return toolError("task not found")
	}
	if currentStatus == "completed" {
		return toolError("completed task is immutable")
	}
	var existingCheckpointID, storedDigest string
	lookupErr := tx.QueryRowContext(ctx, deps.Q(`SELECT id,request_digest FROM task_checkpoints WHERE task_id=$1 AND idempotency_key=$2`), taskID, idem).Scan(&existingCheckpointID, &storedDigest)
	if lookupErr == nil {
		if err := checkTaskRequestDigest(storedDigest, requestDigest); err != nil {
			return toolError(err.Error())
		}
		if err := tx.Commit(); err != nil {
			return toolError(err.Error())
		}
		return jsonResult(map[string]any{"ok": true, "task_id": taskID, "checkpoint_id": existingCheckpointID, "version": current, "idempotent_replay": true})
	}
	if !errors.Is(lookupErr, sql.ErrNoRows) {
		return toolError(lookupErr.Error())
	}
	if current != baseVersion {
		return toolError(fmt.Sprintf("version conflict: current=%d", current))
	}
	now, checkpointID := time.Now().UTC().Format(time.RFC3339Nano), uuid.NewString()
	revision := stringArg(args, "workspace_revision")
	insertResult, err := tx.ExecContext(ctx, deps.Q(`INSERT INTO task_checkpoints
		(id,task_id,idempotency_key,step_id,summary,verified_json,failed_json,next_action,workspace_revision,created_at,request_digest)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT(task_id,idempotency_key) DO NOTHING`),
		checkpointID, taskID, idem, stringArg(args, "step_id"), summary, jsonArg(args, "verified", []string{}),
		jsonArg(args, "failed", []string{}), stringArg(args, "next_action"), revision, now, requestDigest)
	if err != nil {
		return toolError(err.Error())
	}
	if err := tx.QueryRowContext(ctx, deps.Q(`SELECT id,request_digest FROM task_checkpoints WHERE task_id=$1 AND idempotency_key=$2`), taskID, idem).Scan(&checkpointID, &storedDigest); err != nil {
		return toolError(err.Error())
	}
	if err := checkTaskRequestDigest(storedDigest, requestDigest); err != nil {
		return toolError(err.Error())
	}
	if inserted, _ := insertResult.RowsAffected(); inserted == 0 {
		var currentVersion int
		if err := tx.QueryRowContext(ctx, deps.Q(`SELECT version FROM tasks WHERE id=$1`), taskID).Scan(&currentVersion); err != nil {
			return toolError(err.Error())
		}
		if err := tx.Commit(); err != nil {
			return toolError(err.Error())
		}
		return jsonResult(map[string]any{"ok": true, "task_id": taskID, "checkpoint_id": checkpointID, "version": currentVersion, "idempotent_replay": true})
	}
	resolvedBlockerIDs := stringSliceArg(args, "resolved_blocker_ids")
	for _, blockerID := range resolvedBlockerIDs {
		res, err := tx.ExecContext(ctx, deps.Q(`UPDATE task_blockers SET status='resolved',resolved_at=$1
			WHERE id=$2 AND task_id=$3 AND status='active'`), now, blockerID, taskID)
		if err != nil {
			return toolError(err.Error())
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return toolError("active blocker not found: " + blockerID)
		}
	}
	taskStatus := "running"
	if blocker, ok := args["blocker"].(map[string]any); ok && stringArg(blocker, "reason") != "" {
		taskStatus = "blocked"
		_, err = tx.ExecContext(ctx, deps.Q(`INSERT INTO task_blockers(id,task_id,reason,required_decision,status,created_at)
			VALUES($1,$2,$3,$4,'active',$5)`), uuid.NewString(), taskID, stringArg(blocker, "reason"), stringArg(blocker, "required_decision"), now)
		if err != nil {
			return toolError(err.Error())
		}
	}
	if candidates, ok := args["memory_candidates"].([]any); ok {
		for i, raw := range candidates {
			candidate, ok := raw.(map[string]any)
			if !ok {
				return toolError(fmt.Sprintf("memory_candidates[%d] must be an object", i))
			}
			key, value, room, hall := stringArg(candidate, "key"), stringArg(candidate, "value"), stringArg(candidate, "room"), stringArg(candidate, "hall")
			if key == "" || value == "" || room == "" || !IsValidHall(hall) {
				return toolError(fmt.Sprintf("memory_candidates[%d] requires key, value, room, and valid hall", i))
			}
			_, err = tx.ExecContext(ctx, deps.Q(`INSERT INTO task_memory_candidates
				(id,task_id,memory_key,value,room,hall,evidence_receipt_ids,status,created_at)
				VALUES($1,$2,$3,$4,$5,$6,$7,'pending',$8)
				ON CONFLICT(task_id,memory_key) DO UPDATE SET value=$9,room=$10,hall=$11,evidence_receipt_ids=$12,status='pending'`),
				uuid.NewString(), taskID, key, value, room, hall, jsonArg(candidate, "evidence_receipt_ids", []string{}), now,
				value, room, hall, jsonArg(candidate, "evidence_receipt_ids", []string{}))
			if err != nil {
				return toolError(err.Error())
			}
		}
	}
	res, err := tx.ExecContext(ctx, deps.Q(`UPDATE tasks SET status=$1,current_workspace_revision=CASE WHEN $2<>'' THEN $3 ELSE current_workspace_revision END,
		version=version+1,updated_at=$4 WHERE id=$5 AND version=$6`), taskStatus, revision, revision, now, taskID, baseVersion)
	if err != nil {
		return toolError(err.Error())
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return toolError("version conflict")
	}
	_ = taskEvent(ctx, tx, deps.Q, taskID, taskActor(ctx, args), "checkpoint_recorded", map[string]any{"checkpoint_id": checkpointID, "status": taskStatus, "resolved_blockers": resolvedBlockerIDs})
	if err := tx.Commit(); err != nil {
		return toolError(err.Error())
	}
	return jsonResult(map[string]any{"ok": true, "task_id": taskID, "checkpoint_id": checkpointID, "status": taskStatus, "version": baseVersion + 1, "resolved_blockers": len(resolvedBlockerIDs)})
}

type taskValidation struct {
	Valid             bool     `json:"valid"`
	TaskID            string   `json:"task_id"`
	Mode              string   `json:"mode"`
	MissingReceipts   []string `json:"missing_receipts"`
	StaleReceipts     []string `json:"stale_receipts"`
	FailedReceipts    []string `json:"failed_receipts"`
	IncompleteSteps   []string `json:"incomplete_steps"`
	ActiveBlockers    []string `json:"active_blockers"`
	ActiveLeases      []string `json:"active_leases"`
	AuditRequired     bool     `json:"audit_required"`
	ReviewerSatisfied bool     `json:"reviewer_satisfied"`
}

func validateTask(ctx context.Context, deps Deps, taskID, owner, mode string, transaction ...*sql.Tx) (taskValidation, int, error) {
	db, rewrite := deps.DB(), deps.Q
	if db == nil {
		return taskValidation{TaskID: taskID, Mode: mode}, 0, errors.New("database not configured")
	}
	queryRows, queryRow := db.QueryContext, db.QueryRowContext
	if len(transaction) != 0 && transaction[0] != nil {
		queryRows, queryRow = transaction[0].QueryContext, transaction[0].QueryRowContext
	}
	v := taskValidation{TaskID: taskID, Mode: mode, MissingReceipts: []string{}, StaleReceipts: []string{}, FailedReceipts: []string{}, IncompleteSteps: []string{}, ActiveBlockers: []string{}, ActiveLeases: []string{}}
	var risk, revision string
	var version int
	if err := queryRow(ctx, rewrite(`SELECT risk_level,current_workspace_revision,version FROM tasks WHERE id=$1 AND (owner_id=$2 OR owner_id='')`), taskID, owner).Scan(&risk, &revision, &version); err != nil {
		return v, 0, err
	}
	v.AuditRequired = risk == "high"
	type receipt struct {
		id, typ, status, criteriaJSON, rev, evidence, digest string
		exit                                                 sql.NullInt64
	}
	var receipts []receipt
	rows, err := queryRows(ctx, rewrite(`SELECT id,receipt_type,status,criterion_ids_json,workspace_revision,evidence_uri,artifact_digest,exit_code
		FROM task_receipts WHERE task_id=$1 ORDER BY created_at DESC`), taskID)
	if err != nil {
		return v, version, err
	}
	for rows.Next() {
		var r receipt
		if err := rows.Scan(&r.id, &r.typ, &r.status, &r.criteriaJSON, &r.rev, &r.evidence, &r.digest, &r.exit); err != nil {
			rows.Close()
			return v, version, err
		}
		receipts = append(receipts, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return v, version, err
	}
	if err := rows.Close(); err != nil {
		return v, version, err
	}
	criteriaRows, err := queryRows(ctx, rewrite(`SELECT id FROM task_criteria WHERE task_id=$1 AND required=TRUE`), taskID)
	if err != nil {
		return v, version, err
	}
	var criteria []string
	for criteriaRows.Next() {
		var id string
		if err := criteriaRows.Scan(&id); err != nil {
			criteriaRows.Close()
			return v, version, err
		}
		criteria = append(criteria, id)
	}
	if err := criteriaRows.Err(); err != nil {
		criteriaRows.Close()
		return v, version, err
	}
	if err := criteriaRows.Close(); err != nil {
		return v, version, err
	}
	for _, criterionID := range criteria {
		found, stale, failed := false, false, false
		for _, r := range receipts {
			var ids []string
			_ = json.Unmarshal([]byte(r.criteriaJSON), &ids)
			if !containsString(ids, criterionID) {
				continue
			}
			if r.status != "pass" || (r.typ == "command" && (!r.exit.Valid || r.exit.Int64 != 0)) {
				failed = true
				continue
			}
			if revision != "" && r.rev != "" && r.rev != revision {
				stale = true
				continue
			}
			if r.typ == "artifact" {
				verifier, ok := deps.(ArtifactVerifier)
				if r.evidence == "" || r.digest == "" || !ok || verifier.VerifyArtifact(ctx, r.evidence, r.digest) != nil {
					failed = true
					continue
				}
			}
			found = true
			if r.typ == "reviewer" {
				v.ReviewerSatisfied = true
			}
			break
		}
		if !found {
			if stale {
				v.StaleReceipts = append(v.StaleReceipts, criterionID)
			} else if failed {
				v.FailedReceipts = append(v.FailedReceipts, criterionID)
			} else {
				v.MissingReceipts = append(v.MissingReceipts, criterionID)
			}
		}
	}
	stepRows, err := queryRows(ctx, rewrite(`SELECT id FROM task_steps WHERE task_id=$1 AND required=TRUE AND status<>'passed'`), taskID)
	if err != nil {
		return v, version, err
	}
	for stepRows.Next() {
		var id string
		if err := stepRows.Scan(&id); err != nil {
			stepRows.Close()
			return v, version, err
		}
		v.IncompleteSteps = append(v.IncompleteSteps, id)
	}
	if err := stepRows.Err(); err != nil {
		stepRows.Close()
		return v, version, err
	}
	if err := stepRows.Close(); err != nil {
		return v, version, err
	}
	blockRows, err := queryRows(ctx, rewrite(`SELECT id FROM task_blockers WHERE task_id=$1 AND status='active'`), taskID)
	if err != nil {
		return v, version, err
	}
	for blockRows.Next() {
		var id string
		if err := blockRows.Scan(&id); err != nil {
			blockRows.Close()
			return v, version, err
		}
		v.ActiveBlockers = append(v.ActiveBlockers, id)
	}
	if err := blockRows.Err(); err != nil {
		blockRows.Close()
		return v, version, err
	}
	if err := blockRows.Close(); err != nil {
		return v, version, err
	}
	leaseRows, err := queryRows(ctx, rewrite(`SELECT step_id FROM task_leases WHERE task_id=$1 AND expires_at>$2`), taskID, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return v, version, err
	}
	for leaseRows.Next() {
		var id string
		if err := leaseRows.Scan(&id); err != nil {
			leaseRows.Close()
			return v, version, err
		}
		v.ActiveLeases = append(v.ActiveLeases, id)
	}
	if err := leaseRows.Err(); err != nil {
		leaseRows.Close()
		return v, version, err
	}
	if err := leaseRows.Close(); err != nil {
		return v, version, err
	}
	if v.AuditRequired && !v.ReviewerSatisfied {
		for _, r := range receipts {
			if r.typ == "reviewer" && r.status == "pass" && (revision == "" || r.rev == revision) {
				v.ReviewerSatisfied = true
				break
			}
		}
	}
	v.Valid = len(v.MissingReceipts) == 0 && len(v.StaleReceipts) == 0 && len(v.FailedReceipts) == 0 && len(v.IncompleteSteps) == 0 && len(v.ActiveBlockers) == 0 && len(v.ActiveLeases) == 0 && (!v.AuditRequired || v.ReviewerSatisfied)
	return v, version, nil
}

func containsString(values []string, needle string) bool {
	for _, value := range values {
		if value == needle {
			return true
		}
	}
	return false
}

// TaskEvidenceReport summarizes the observed evidence without exposing receipt contents.
type TaskEvidenceReport struct {
	TaskID              string `json:"task_id"`
	Version             int    `json:"version"`
	Valid               bool   `json:"valid"`
	MissingReceiptCount int    `json:"missing_receipt_count"`
	StaleReceiptCount   int    `json:"stale_receipt_count"`
	FailedReceiptCount  int    `json:"failed_receipt_count"`
	IncompleteStepCount int    `json:"incomplete_step_count"`
	ActiveBlockerCount  int    `json:"active_blocker_count"`
	ActiveLeaseCount    int    `json:"active_lease_count"`
	AuditRequired       bool   `json:"audit_required"`
	ReviewerSatisfied   bool   `json:"reviewer_satisfied"`
}

// ReadOwnedTaskEvidence evaluates an existing task under the caller's
// authorization fence. It neither records a heartbeat nor modifies the ledger.
func ReadOwnedTaskEvidence(ctx context.Context, deps Deps, tx *sql.Tx, policy access.SQLPolicy, taskID string) (TaskEvidenceReport, error) {
	if tx == nil || policy.DB != deps.DB() {
		return TaskEvidenceReport{}, errors.New("task evidence requires an authorization transaction")
	}
	actor := deps.MetadataActor(ctx)
	if actor.UserID == "" || actor.TrustedLocal || actor.Credential.Kind == "" {
		return TaskEvidenceReport{}, sql.ErrNoRows
	}
	var owned int
	if err := tx.QueryRowContext(ctx, deps.Q("SELECT 1 FROM tasks WHERE id=$1 AND owner_id=$2"), taskID, actor.UserID).Scan(&owned); err != nil {
		return TaskEvidenceReport{}, err
	}
	ctx = context.WithValue(ctx, artifactReadPolicyKey{}, policy.WithReadTransaction(tx))
	v, version, err := validateTask(ctx, deps, taskID, actor.UserID, "completion", tx)
	if err != nil {
		return TaskEvidenceReport{}, err
	}
	return TaskEvidenceReport{
		TaskID: taskID, Version: version, Valid: v.Valid,
		MissingReceiptCount: len(v.MissingReceipts), StaleReceiptCount: len(v.StaleReceipts),
		FailedReceiptCount: len(v.FailedReceipts), IncompleteStepCount: len(v.IncompleteSteps),
		ActiveBlockerCount: len(v.ActiveBlockers), ActiveLeaseCount: len(v.ActiveLeases),
		AuditRequired: v.AuditRequired, ReviewerSatisfied: v.ReviewerSatisfied,
	}, nil
}

func ToolTaskValidate(ctx context.Context, deps Deps, args map[string]any) ToolResult {
	if deps.DB() == nil {
		return toolError("database not configured")
	}
	taskID, mode := stringArg(args, "task_id"), stringArg(args, "mode")
	if mode == "" {
		mode = "completion"
	}
	if taskID == "" || (mode != "checkpoint" && mode != "completion") {
		return toolError("task_id and checkpoint|completion mode required")
	}
	v, version, err := validateTask(ctx, deps, taskID, taskOwner(ctx), mode)
	if err != nil {
		return toolError("task not found")
	}
	out := map[string]any{}
	b, _ := json.Marshal(v)
	_ = json.Unmarshal(b, &out)
	out["version"] = version
	if !v.Valid {
		deps.LogHeartbeat("task_validation_failed", map[string]any{
			"task_id": taskID, "mode": mode, "missing_receipts": len(v.MissingReceipts),
			"stale_receipts": len(v.StaleReceipts), "failed_receipts": len(v.FailedReceipts),
			"incomplete_steps": len(v.IncompleteSteps), "active_blockers": len(v.ActiveBlockers),
			"active_leases": len(v.ActiveLeases), "at": time.Now().UTC().Format(time.RFC3339Nano),
		})
	}
	return jsonResult(out)
}

// ToolTaskBootstrap returns a bounded recovery snapshot scoped to one task.
func ToolTaskBootstrap(ctx context.Context, deps Deps, args map[string]any) ToolResult {
	taskID := stringArg(args, "task_id")
	if taskID == "" {
		return toolError("task_id required")
	}
	maxTokens := intArg(args, "max_tokens", taskDefaultBootstrapTokens)
	if maxTokens < 100 {
		maxTokens = 100
	}
	if maxTokens > 4000 {
		maxTokens = 4000
	}
	db := deps.DB()
	if db == nil {
		return toolError("database not configured")
	}
	owner := taskOwner(ctx)
	var collection, room, objective, risk, status, revision string
	var version int
	if err := db.QueryRowContext(ctx, deps.Q(`SELECT collection_name,room,objective,risk_level,status,version,current_workspace_revision FROM tasks WHERE id=$1 AND (owner_id=$2 OR owner_id='')`), taskID, owner).Scan(&collection, &room, &objective, &risk, &status, &version, &revision); err != nil {
		return toolError("task not found")
	}
	criteria := queryMaps(ctx, db, deps.Q, `SELECT id,description,required,verification_json FROM task_criteria WHERE task_id=$1 ORDER BY created_at`, taskID)
	steps := queryMaps(ctx, db, deps.Q, `SELECT id,description,status,required,dependencies_json,criterion_ids_json,action_json,attempts,position FROM task_steps WHERE task_id=$1 ORDER BY position`, taskID)
	for _, step := range steps {
		var action any
		if json.Unmarshal([]byte(fmt.Sprint(step["action_json"])), &action) == nil {
			step["action"] = action
		}
		delete(step, "action_json")
	}
	blockers := queryMaps(ctx, db, deps.Q, `SELECT id,reason,required_decision,status,created_at FROM task_blockers WHERE task_id=$1 AND status='active' ORDER BY created_at`, taskID)
	checkpoint := queryMaps(ctx, db, deps.Q, `SELECT id,step_id,summary,verified_json,failed_json,next_action,workspace_revision,created_at FROM task_checkpoints WHERE task_id=$1 ORDER BY created_at DESC LIMIT 1`, taskID)
	memories := queryMaps(ctx, db, deps.Q, `SELECT id,key,value,hall,room,is_pinned,pin_priority FROM memories WHERE collection_name=$1 AND (owner_id=$2 OR owner_id='') AND superseded_by='' AND valid_until IS NULL AND (room=$3 OR room='') AND hall IN ('decision','discovery','fact') ORDER BY is_pinned DESC,pin_priority DESC,updated_at DESC LIMIT 12`, collection, owner, room)
	nextStep := map[string]any{}
	passed := map[string]bool{}
	for _, s := range steps {
		if s["status"] == "passed" {
			passed[fmt.Sprint(s["id"])] = true
		}
	}
	for _, s := range steps {
		if s["status"] != "pending" && s["status"] != "failed" {
			continue
		}
		var ds []string
		_ = json.Unmarshal([]byte(fmt.Sprint(s["dependencies_json"])), &ds)
		ok := true
		for _, d := range ds {
			if !passed[d] {
				ok = false
			}
		}
		if ok {
			nextStep = s
			break
		}
	}
	// Surface expired active-step leases (finding M18, 2026-09-03 review):
	// an actor that died holding a lease leaves its step 'active' forever —
	// bootstrap must call this out so a recovery flow can re-claim.
	expiredSteps := queryMaps(ctx, db, deps.Q, `SELECT s.id, s.description, l.actor_id, l.expires_at
		FROM task_steps s JOIN task_leases l ON l.step_id = s.id AND l.task_id = s.task_id
		WHERE s.task_id=$1 AND s.status='active' AND l.expires_at <= $2`, taskID, time.Now().UTC().Format(time.RFC3339Nano))
	bundle := map[string]any{"task_id": taskID, "collection": collection, "room": room, "objective": objective, "risk_level": risk, "status": status, "version": version, "workspace_revision": revision, "criteria": criteria, "steps": steps, "active_blockers": blockers, "expired_leases": expiredSteps, "last_checkpoint": checkpoint, "next_step": nextStep, "memories": memories, "scope_status": "exact", "max_tokens": maxTokens}
	if !boundBootstrapBundle(bundle, maxTokens) {
		return toolError("token budget is too small to include safety-critical task state")
	}
	return jsonResult(bundle)
}

func boundBootstrapBundle(bundle map[string]any, maxTokens int) bool {
	measure := func() int {
		delete(bundle, "tokens_used")
		base, _ := json.Marshal(bundle)
		// Reserve enough bytes for the comma, key, and a conservatively wide
		// integer before measuring the final representation.
		bundle["tokens_used"] = (len(base) + 32 + 3) / 4
		encoded, _ := json.Marshal(bundle)
		actual := (len(encoded) + 3) / 4
		bundle["tokens_used"] = actual
		return actual
	}
	fits := func() bool { return measure() <= maxTokens }
	if fits() {
		return true
	}

	if memories, ok := bundle["memories"].([]map[string]any); ok {
		for len(memories) > 0 && !fits() {
			memories = memories[:len(memories)-1]
			bundle["memories"] = memories
		}
	}
	if fits() {
		return true
	}

	// next_step already carries the actionable recovery point, so the full
	// historical plan can be omitted before any safety-critical blocker data.
	bundle["steps"] = []map[string]any{}
	if next, ok := bundle["next_step"].(map[string]any); ok {
		bundle["next_step"] = compactBootstrapMap(next, []string{"id", "status", "description"}, 96)
	}
	if fits() {
		return true
	}

	if criteria, ok := bundle["criteria"].([]map[string]any); ok {
		compact := make([]map[string]any, 0, len(criteria))
		for _, criterion := range criteria {
			compact = append(compact, compactBootstrapMap(criterion, []string{"id", "required"}, 0))
		}
		bundle["criteria"] = compact
	}
	if fits() {
		return true
	}
	bundle["criteria"] = []map[string]any{}

	if checkpoints, ok := bundle["last_checkpoint"].([]map[string]any); ok && len(checkpoints) > 0 {
		bundle["last_checkpoint"] = []map[string]any{compactBootstrapMap(checkpoints[0], []string{"id", "summary", "next_action", "workspace_revision"}, 64)}
	}
	bundle["objective"] = truncateBootstrapString(fmt.Sprint(bundle["objective"]), 96)
	bundle["collection"] = truncateBootstrapString(fmt.Sprint(bundle["collection"]), 48)
	bundle["room"] = truncateBootstrapString(fmt.Sprint(bundle["room"]), 48)
	if fits() {
		return true
	}

	bundle["last_checkpoint"] = []map[string]any{}
	bundle["next_step"] = map[string]any{}
	bundle["objective"] = truncateBootstrapString(fmt.Sprint(bundle["objective"]), 32)
	// Active blockers are deliberately retained. Returning an explicit error is
	// safer than silently hiding blockers merely to satisfy a tiny budget.
	return fits()
}

func compactBootstrapMap(source map[string]any, keys []string, stringLimit int) map[string]any {
	out := make(map[string]any, len(keys))
	for _, key := range keys {
		value, ok := source[key]
		if !ok {
			continue
		}
		if text, ok := value.(string); ok && stringLimit > 0 {
			value = truncateBootstrapString(text, stringLimit)
		}
		out[key] = value
	}
	return out
}

func truncateBootstrapString(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	if limit <= 3 {
		return value[:limit]
	}
	return value[:limit-3] + "..."
}

// queryMaps is a small dynamic scanner used only for bounded bootstrap views.
func queryMaps(ctx context.Context, db *sql.DB, rewrite func(string) string, query string, args ...any) []map[string]any {
	rows, err := db.QueryContext(ctx, rewrite(query), args...)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	out := []map[string]any{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if rows.Scan(ptrs...) != nil {
			continue
		}
		m := map[string]any{}
		for i, c := range cols {
			v := vals[i]
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			m[c] = v
		}
		out = append(out, m)
	}
	return out
}

type taskArtifactGuardKey struct{}
type taskArtifactGuards map[string]func()

func (guards taskArtifactGuards) release() {
	for key, release := range guards {
		release()
		delete(guards, key)
	}
}

// RetainArtifactGuard borrows the private completion lifetime. Only completion
// creates this scope; tool arguments cannot supply it. Verifiers run sequentially.
func RetainArtifactGuard(ctx context.Context, key string, acquire func() (func(), error)) (bool, error) {
	guards, ok := ctx.Value(taskArtifactGuardKey{}).(taskArtifactGuards)
	if !ok {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if _, held := guards[key]; held {
		return true, nil
	}
	release, err := acquire()
	if err != nil {
		return true, err
	}
	guards[key] = release
	return true, nil
}

// ToolTaskComplete validates and transitions under the same bounded SQL fence.
func ToolTaskComplete(ctx context.Context, deps Deps, args map[string]any) ToolResult {
	if deps.DB() == nil {
		return toolError("database not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	actor := deps.MetadataActor(ctx)
	if !actor.TrustedLocal && actor.Credential.ExpiresAt > 0 {
		var expiryCancel context.CancelFunc
		ctx, expiryCancel = context.WithDeadline(ctx, time.Unix(actor.Credential.ExpiresAt, 0))
		defer expiryCancel()
	}
	taskID := stringArg(args, "task_id")
	expected := intArg(args, "expected_version", 0)
	if taskID == "" || expected < 1 {
		return toolError("task_id and positive expected_version required")
	}
	policy := access.SQLPolicy{DB: deps.DB(), Q: deps.Q}
	var tx *sql.Tx
	var err error
	if actor.TrustedLocal {
		tx, err = deps.DB().BeginTx(ctx, nil)
	} else {
		tx, policy, err = policy.BeginMetadataWrite(ctx, actor, memoryCommitSQLite(deps))
	}
	if err != nil {
		return toolError(err.Error())
	}
	guards := taskArtifactGuards{}
	finish := func() { _ = tx.Rollback(); guards.release() }
	defer finish()
	// Match metadata/memory writer ordering, then acquire project locks only
	// while verifying used evidence. Serialization bounds multi-project ordering.
	if memoryCommitSQLite(deps) {
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET id=id WHERE 1=0"); err != nil {
			return toolError(err.Error())
		}
	} else {
		if _, err := tx.ExecContext(ctx, "LOCK TABLE memories IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return toolError(err.Error())
		}
	}
	policy = policy.WithReadTransaction(tx)
	if err := memoryCommitRecheck(ctx, policy, actor); err != nil {
		return toolError(err.Error())
	}
	// Idempotent completion replay (finding M20, 2026-09-03 review): if the
	// task is already completed, return success with the stored terminal
	// version instead of a version conflict.
	var doneStatus string
	var doneVersion int
	if err := tx.QueryRowContext(ctx, deps.Q(`SELECT status,version FROM tasks WHERE id=$1 AND (owner_id=$2 OR owner_id='')`), taskID, taskOwner(ctx)).Scan(&doneStatus, &doneVersion); err == nil && doneStatus == "completed" {
		return jsonResult(map[string]any{"ok": true, "task_id": taskID, "status": "completed", "version": doneVersion, "already_completed": true})
	}
	ctx = context.WithValue(ctx, artifactReadPolicyKey{}, policy)
	ctx = context.WithValue(ctx, taskArtifactGuardKey{}, guards)
	v, current, err := validateTask(ctx, deps, taskID, taskOwner(ctx), "completion", tx)
	if err != nil {
		return toolError("task not found")
	}
	if current != expected {
		return toolError(fmt.Sprintf("version conflict: current=%d", current))
	}
	if !v.Valid {
		finish()
		deps.LogHeartbeat("task_completion_rejected", map[string]any{"task_id": taskID, "version": current, "validation": v, "at": time.Now().UTC().Format(time.RFC3339Nano)})
		return jsonResult(map[string]any{"ok": false, "task_id": taskID, "validation": v, "version": current})
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, deps.Q(`UPDATE tasks SET status='completed',version=version+1,updated_at=$1,completed_at=$2 WHERE id=$3 AND version=$4 AND status<>'completed'`), now, now, taskID, expected)
	if err != nil {
		return toolError(err.Error())
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return toolError("version conflict or task already completed")
	}
	promoted, rejected, err := promoteTaskMemories(ctx, deps, tx, taskID)
	if err != nil {
		return toolError(err.Error())
	}
	if err := taskEvent(ctx, tx, deps.Q, taskID, taskActor(ctx, args), "task_completed", map[string]any{"version": expected + 1}); err != nil {
		return toolError(err.Error())
	}
	if err := memoryCommitRecheck(ctx, policy, actor); err != nil {
		return toolError(err.Error())
	}
	if err := tx.Commit(); err != nil {
		return toolError(err.Error())
	}
	finish()
	syncTaskMemoryIndex(ctx, deps, taskID)
	deps.LogHeartbeat("task_completed", map[string]any{"task_id": taskID, "promoted_memories": promoted, "rejected_memories": rejected, "at": now})
	return jsonResult(map[string]any{"ok": true, "task_id": taskID, "status": "completed", "version": expected + 1, "promoted_memories": promoted, "rejected_memories": rejected})
}

func promoteTaskMemories(ctx context.Context, deps Deps, tx *sql.Tx, taskID string) (int, int, error) {
	var collection string
	if err := tx.QueryRowContext(ctx, deps.Q(`SELECT collection_name FROM tasks WHERE id=$1`), taskID).Scan(&collection); err != nil {
		return 0, 0, err
	}
	rows, err := tx.QueryContext(ctx, deps.Q(`SELECT id,memory_key,value,room,hall,evidence_receipt_ids FROM task_memory_candidates WHERE task_id=$1 AND status='pending' ORDER BY memory_key`), taskID)
	if err != nil {
		return 0, 0, err
	}
	type candidate struct{ id, key, value, room, hall, evidence string }
	var items []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.key, &c.value, &c.room, &c.hall, &c.evidence); err != nil {
			rows.Close()
			return 0, 0, err
		}
		items = append(items, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, 0, err
	}
	promoted, rejected := 0, 0
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, c := range items {
		var evidence []string
		valid := json.Unmarshal([]byte(c.evidence), &evidence) == nil && len(evidence) > 0 && IsValidHall(c.hall) && c.room != ""
		if c.hall == "event" && !absoluteDateRE.MatchString(c.value) {
			valid = false
		}
		verification, evidenceErr := memoryCommitValidateEvidence(ctx, tx, deps, taskOwner(ctx), collection, memoryCommitCandidate{SourceTaskID: taskID, SourceReceiptIDs: evidence})
		if evidenceErr != nil {
			if ctx.Err() != nil {
				return 0, 0, ctx.Err()
			}
			valid = false
		}
		if !valid {
			if _, err := tx.ExecContext(ctx, deps.Q(`UPDATE task_memory_candidates SET status='rejected' WHERE id=$1`), c.id); err != nil {
				return 0, 0, err
			}
			rejected++
			continue
		}
		var memoryID, existingValue, memType, ownerID string
		// A task publishes into its own namespace. A shared fact with the
		// same key must not become an implicit globally writable target.
		err := tx.QueryRowContext(ctx, deps.Q(`SELECT id,value,type,owner_id FROM memories WHERE key=$1 AND collection_name=$2 AND owner_id=$3 AND superseded_by='' AND valid_until IS NULL`), c.key, collection, taskOwner(ctx)).Scan(&memoryID, &existingValue, &memType, &ownerID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, 0, err
		}
		oldID := ""
		changed := err != nil || existingValue != c.value
		if err == nil && changed {
			oldID = memoryID
			memoryID = uuid.NewString()
			res, err := tx.ExecContext(ctx, deps.Q(`UPDATE memories SET key=$1,superseded_by=$2,supersession_reason=$3,valid_until=$4,updated_at=$5 WHERE id=$6 AND superseded_by='' AND valid_until IS NULL AND value=$7`), c.key+"#superseded:"+oldID, memoryID, "verified long-horizon task outcome", now, now, oldID, existingValue)
			if err != nil {
				return 0, 0, err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return 0, 0, fmt.Errorf("memory changed during task promotion")
			}
		} else if err != nil {
			memoryID, ownerID, memType = uuid.NewString(), taskOwner(ctx), "project"
		}
		if changed {
			value := memoryCommitCandidate{Key: c.key, Value: c.value, Room: c.room, Hall: c.hall, SourceTaskID: taskID, SourceReceiptIDs: evidence, VerificationStatus: verification}
			if err := memoryCommitInsert(ctx, tx, deps, memoryID, value, ownerID, collection, memType, oldID); err != nil {
				return 0, 0, err
			}
			if provider, ok := deps.(interface{ MemoryIndexOutbox() *memoryindex.Store }); ok && provider.MemoryIndexOutbox() != nil {
				if oldID != "" && deps.HasCollections() {
					if _, err := provider.MemoryIndexOutbox().EnqueueTx(ctx, tx, memoryindex.Job{MemoryID: oldID, Operation: "delete_vector", Collection: collection, OwnerID: ownerID, Digest: "delete:" + oldID}); err != nil {
						return 0, 0, err
					}
				}
				if provider.MemoryIndexOutbox().Paused || deps.EmbedAvailable() {
					if _, err := provider.MemoryIndexOutbox().EnqueueTx(ctx, tx, memoryindex.Job{MemoryID: memoryID, Operation: "upsert_vector", Collection: collection, OwnerID: ownerID, Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(c.key+"\x00"+c.value))), Model: deps.EmbedModel()}); err != nil {
						return 0, 0, err
					}
				}
			}
		}
		res, err := tx.ExecContext(ctx, deps.Q(`UPDATE memories SET source_task_id=$1,source_receipt_ids=$2,verification_status=$3 WHERE id=$4 AND superseded_by='' AND valid_until IS NULL AND value=$5`), taskID, c.evidence, verification, memoryID, c.value)
		if err != nil {
			return 0, 0, err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return 0, 0, fmt.Errorf("memory changed during task promotion")
		}
		if _, err := tx.ExecContext(ctx, deps.Q(`INSERT INTO task_memory_links(task_id,memory_id,relation,created_at) VALUES($1,$2,'produced',$3) ON CONFLICT DO NOTHING`), taskID, memoryID, now); err != nil {
			return 0, 0, err
		}
		if _, err := tx.ExecContext(ctx, deps.Q(`UPDATE task_memory_candidates SET status='promoted' WHERE id=$1`), c.id); err != nil {
			return 0, 0, err
		}
		promoted++
	}
	return promoted, rejected, nil
}

// Preserve synchronous indexing for embedders that do not expose an outbox.
// SQL outcomes are already durable; configured servers use transactional jobs.
func syncTaskMemoryIndex(ctx context.Context, deps Deps, taskID string) {
	if provider, ok := deps.(interface{ MemoryIndexOutbox() *memoryindex.Store }); ok && provider.MemoryIndexOutbox() != nil {
		return
	}
	if !deps.EmbedAvailable() && !deps.HasCollections() {
		return
	}
	rows, err := deps.DB().QueryContext(ctx, deps.Q(`SELECT m.id,m.key,m.value,m.type,m.collection_name,m.supersedes_memory_id FROM memories m JOIN task_memory_links l ON l.memory_id=m.id WHERE l.task_id=$1 AND m.superseded_by='' AND m.valid_until IS NULL`), taskID)
	if err != nil {
		return
	}
	type indexedMemory struct{ id, key, value, memType, collection, oldID string }
	var items []indexedMemory
	for rows.Next() {
		var m indexedMemory
		if err := rows.Scan(&m.id, &m.key, &m.value, &m.memType, &m.collection, &m.oldID); err != nil {
			rows.Close()
			return
		}
		items = append(items, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return
	}
	for _, m := range items {
		if m.oldID != "" && deps.HasCollections() {
			_ = deps.CollectionDelete(memoryCollectionName(m.collection), m.oldID)
		}
		if deps.EmbedAvailable() {
			indexMemorySync(deps, m.collection, m.id, m.key, m.value, m.memType)
		}
	}
}
