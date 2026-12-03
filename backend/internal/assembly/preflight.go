package assembly

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"vpn-sub/internal/config"
	"vpn-sub/internal/proxygroup"
)

// CheckBackupProxyGroups 读取装配使用的代理组定义。
func CheckBackupProxyGroups(ctx context.Context, db *sql.DB) (int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, definition_json FROM proxy_groups`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return id, err
		}
		var definition *proxygroup.Definition
		if err := json.Unmarshal([]byte(raw), &definition); err != nil || definition == nil {
			return id, errors.New("无法读取代理组定义")
		}
	}
	return 0, rows.Err()
}

// CheckBackupBlueprints 读取历史及现行蓝图。历史选择可引用已经移除的节点、
// 组、素材，正如编辑页允许报告失效引用，版本 owner 本身仍须一致。
func CheckBackupBlueprints(ctx context.Context, db *sql.DB, key []byte) (int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT b.id, b.target_syntax, b.fixed_params_json, b.selection_json,
		b.custom_rules_json, b.render_plan_json, b.platform_id, b.rule_id, v.owner_type, v.owner_id, s.platform_id
		FROM assembly_blueprints b JOIN versions v ON v.id = b.version_id
		LEFT JOIN subscriptions s ON v.owner_type = 'subscription' AND s.id = v.owner_id`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, owner int64
		var target TargetSyntax
		var fixed, selection, custom, plan, kind string
		var platform, rule, ownerPlatform sql.NullInt64
		if err := rows.Scan(&id, &target, &fixed, &selection, &custom, &plan, &platform, &rule, &kind, &owner, &ownerPlatform); err != nil {
			return id, err
		}
		switch target {
		case SrConf:
			if kind != "rule" || platform.Valid || (rule.Valid && rule.Int64 != owner) {
				return id, errors.New("规则蓝图的版本归属无效")
			}
		case ClashYAML, SrSubs, GenericSubs:
			if kind != "subscription" || !ownerPlatform.Valid || rule.Valid ||
				(platform.Valid && platform.Int64 != ownerPlatform.Int64) {
				return id, errors.New("订阅蓝图的版本归属无效")
			}
		default:
			return id, errors.New("不支持的蓝图目标")
		}
		var fixedParams OrderedMap
		var selected *blueprintSelection
		var rules []RuleLine
		if json.Unmarshal([]byte(fixed), &fixedParams) != nil ||
			json.Unmarshal([]byte(selection), &selected) != nil || selected == nil ||
			json.Unmarshal([]byte(custom), &rules) != nil {
			return id, errors.New("无法读取蓝图配置")
		}
		decoded, err := decodeRenderPlan(plan, func(ciphertext string) ([]byte, error) {
			return config.Decrypt(ciphertext, key)
		})
		if err != nil {
			return id, err
		}
		if target == ClashYAML {
			if !readableClashPlan(decoded) {
				return id, errors.New("无法读取 Clash 渲染计划")
			}
		} else {
			var stored map[string]json.RawMessage
			if err := json.Unmarshal([]byte(decoded), &stored); err != nil || stored == nil {
				return id, errors.New("无法读取蓝图渲染计划")
			}
		}
	}
	return 0, rows.Err()
}

func readableClashPlan(raw string) bool {
	var plan *ClashPlan
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&plan); err == nil && plan != nil {
		_, err := decoder.Token()
		return errors.Is(err, io.EOF)
	}
	legacy, err := IsLegacyClashPlan(raw)
	return err == nil && legacy
}
