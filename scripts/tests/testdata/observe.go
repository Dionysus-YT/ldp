// 只在 go test 覆盖层中包裹生成器，进程间仅传递合成输入和结果的摘要。
package commandgen

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

func (g *Generator) Generate(request Request) (Result, error) {
	input, err := json.Marshal(request)
	if err != nil {
		panic("请求摘要失败")
	}
	result, failure := g.generateForComparison(request)
	output, err := json.Marshal([]any{result, failure})
	if err != nil {
		panic("结果摘要失败")
	}
	fmt.Printf("LDP_COMMAND %x %t %x\n", sha256.Sum256(input), failure == nil, sha256.Sum256(output))
	return result, failure
}
