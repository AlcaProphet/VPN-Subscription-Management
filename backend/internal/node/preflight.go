package node

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"vpn-sub/internal/config"
)

// CheckBackupNodes 复用节点读取器（包括历史状态派生），流式验证所有节点的持久结构和密文。
func CheckBackupNodes(ctx context.Context, db *sql.DB, key []byte) (int64, error) {
	rows, err := db.QueryContext(ctx, selectNodes)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return n.ID, err
		}
		proto, err := GetProtocol(n.Protocol)
		if err != nil {
			return n.ID, err
		}
		if n.StateFormatVersion < 1 || n.StateFormatVersion > currentStateFormatVersion || n.ProtocolJSON == nil {
			return n.ID, errors.New("不支持的节点状态表示")
		}
		for _, path := range ConcreteSensitivePaths(n.ProtocolJSON, SensitiveFieldsOf(n.Protocol)) {
			value, _ := GetPath(n.ProtocolJSON, path)
			text, _ := value.(string)
			// 现行渲染也读取历史明文及 Xray 派生字段。
			if ciphertext, ok := strings.CutPrefix(text, encPrefix); ok {
				plain, err := config.Decrypt(ciphertext, key)
				if err != nil {
					return n.ID, err
				}
				SetPath(n.ProtocolJSON, path, string(plain))
			}
		}
		for _, ext := range n.extensionRecords {
			if _, err := validateExtensionTargets(ext.Targets); err != nil {
				return n.ID, err
			}
			if _, err := config.Decrypt(strings.TrimPrefix(ext.PayloadEnc, extEncPrefix), key); err != nil {
				return n.ID, err
			}
		}
		if n.Source == "manual" {
			params := normalizeProtocolParameters(proto, n.ProtocolJSON)
			state := n.CurrentState
			if n.StateFormatVersion == 1 {
				// v1 可以只保存 protocol_json；从现行投影补出分支和开关。
				state = DeriveCurrentState(proto, params)
				state.Selectors = n.CurrentState.Selectors
			}
			state = hydrateCurrentStateForRead(proto, state, params, n.StateFormatVersion)
			if err := ValidateCurrentState(proto, state, params); err != nil {
				return n.ID, err
			}
			if err := ValidateEndpoint(proto, state, n.Host, n.Port); err != nil {
				return n.ID, err
			}
		}
	}
	return 0, rows.Err()
}
