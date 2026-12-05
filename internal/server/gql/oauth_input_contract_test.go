// 职责: 用真实可执行 GraphQL schema 校验前端实际渠道 mutation 的 OAuth 输入契约。
// 关联文件:
//   frontend/src/features/channels/data/oauth-input-contract.test.mjs
//   internal/server/gql/axonhub.graphql
//   internal/server/gql/generated.go
// 注意事项: 仅解析操作与校验变量；不执行 resolver，不连接数据库或供应商。
package gql

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/validator"
)

func TestOAuthInputContract(t *testing.T) {
	type contractCase struct {
		Name        string         `json:"name"`
		Query       string         `json:"query"`
		Variables   map[string]any `json:"variables"`
		ExpectError string         `json:"expectError"`
	}
	fixture := struct {
		Queries map[string]string `json:"queries"`
		Cases   []contractCase    `json:"cases"`
	}{
		Queries: map[string]string{
			"update": `mutation Update($id: ID!, $input: UpdateChannelInput!) { updateChannel(id: $id, input: $input) { id } }`,
		},
		Cases: []contractCase{
			{Name: "supported", Query: "update", Variables: map[string]any{"id": "fixture", "input": map[string]any{"credentials": map[string]any{"oauth": map[string]any{"accessToken": "fixture-access"}}}}},
			{Name: "unknown_field_control", Query: "update", Variables: map[string]any{"id": "fixture", "input": map[string]any{"credentials": map[string]any{"oauth": map[string]any{"accessToken": "fixture-access", "accountID": "fixture-account"}}}}, ExpectError: "accountID"},
		},
	}
	if payload := os.Getenv("AXONHUB_OAUTH_INPUT_CONTRACT"); payload != "" {
		fixture.Queries = nil
		fixture.Cases = nil
		require.NoError(t, json.Unmarshal([]byte(payload), &fixture))
	}
	require.NotEmpty(t, fixture.Cases)
	schema := NewExecutableSchema(Config{Resolvers: &Resolver{}}).Schema()
	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			query, ok := fixture.Queries[tc.Query]
			require.True(t, ok, "query must come from the production mutation capture")
			doc, errs := gqlparser.LoadQuery(schema, query)
			require.Empty(t, errs, "actual mutation must validate against the executable schema")
			require.Len(t, doc.Operations, 1)
			_, err := validator.VariableValues(schema, doc.Operations[0], tc.Variables)
			if tc.ExpectError != "" {
				require.Error(t, err, "negative control must reject an unknown nested OAuth input field")
				require.Contains(t, err.Error(), tc.ExpectError)
				t.Logf("negative control rejected %s", tc.ExpectError)
				return
			}
			require.NoError(t, err, "production mutation variables must pass real schema validation")
		})
	}
}
