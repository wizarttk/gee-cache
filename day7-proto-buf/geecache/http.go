// 引入 Protobuf 后，http.go 的关键在于:
// 将HTTP请求和响应的载荷从原始的字节流（或者字符串）转换为 Protobuf 编码的二进制数据
package geecache

import (
	"fmt"
	"geecache/consistenthash"
	pb "geecache/geecachepb" // NEW: 导入 Protobuf 生成的包
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto" // NEW: 导入 Protobuf 库
)

const (
	defaultBasePath = "/_geecache/"
	defaultReplicas = 50
)

type HTTPPool struct {
	self        string
	basePath    string
	mu          sync.Mutex
	peers       *consistenthash.Map
	httpGetters map[string]*httpGetter
}

func NewHTTPPool(self string) *HTTPPool {
	return &HTTPPool{
		self:     self,
		basePath: defaultBasePath,
	}
}

func (p *HTTPPool) Log(format string, v ...interface{}) {
	log.Printf("[Server %s] %s", p.self, fmt.Sprintf(format, v...))
}

// 作为 HTTP 服务端：
// 发送请求时，需要将请求参数编码为 Protobuf
// 接收请求时，需要将 Protobuf 编码的响应数据解码
func (p *HTTPPool) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, p.basePath) {
		panic("HTTPPool serving unexpected path: " + r.URL.Path)
	}

	p.Log("%s %s", r.Method, r.URL.Path)

	parts := strings.SplitN(r.URL.Path[len(p.basePath):], "/", 2)
	if len(parts) != 2 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	groupName := parts[0]
	key := parts[1]

	group := GetGroup(groupName)
	if group == nil {
		http.Error(w, "no such group: "+groupName, http.StatusNotFound)
		return
	}

	view, err := group.Get(key)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// NEW:
	// 核心改动：将获取到的缓存数据封装为 Protobuf Response 并进行编码（序列化），后续响应客户端
	// 1. 创建 pb.Response 实例
	// 2. 将 ByteView 的数据转换为 []byte 赋值给 Response 的 Value 字段
	// 3. 使用 proto.Marshal 将 pb.Response 实例编码为紧凑的 Protobuf 二进制格式
	body, err := proto.Marshal(&pb.Response{Value: view.ByteSlice()})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(body)
}

func (p *HTTPPool) Set(peers ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.peers = consistenthash.New(defaultReplicas, nil)
	p.peers.Add(peers...)
	p.httpGetters = make(map[string]*httpGetter, len(peers))
	for _, peer := range peers {
		p.httpGetters[peer] = &httpGetter{baseURL: peer + p.basePath}
	}
}

func (p *HTTPPool) PickPeer(key string) (PeerGetter, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if peer := p.peers.Get(key); peer != "" && peer != p.self {
		p.Log("Pick peer %s", peer)
		return p.httpGetters[peer], true
	}
	return nil, false
}

var _ PeerPicker = (*HTTPPool)(nil)

type httpGetter struct {
	baseURL string
}

// 作为 HTTP 客户端：
// 发送请求时，需要将请求参数编码为 Protobuf
// 接收响应时，需要将 Protobuf 编码的响应数据编码
func (h *httpGetter) Get(in *pb.Request, out *pb.Response) error { // PERF: 签名改变：现在接受 Protobuf Request 和 Response
	u := fmt.Sprintf(
		"%v%v/%v",
		h.baseURL,
		url.QueryEscape(in.GetGroup()), // PERF:从 protobuf Request 中获取 Group
		url.QueryEscape(in.GetKey()),   // PERF:从 protobuf Request 中获取 Key
		//
		// 问题：为什么拼接请求url的时候用的是in.GetGroup()和in.GetKey()而不是in.Group和in.Key？
		// 尽管对于像 string 这样的简单字段，直接访问 in.Group 和调用 in.GetGroup() 在大多数情况下结果是相同的，
		// 但使用 in.GetGroup() 和 in.GetKey() 是一种更规范、安全和未来兼容的做法。
		// 它确保了在字段未设置或存在特殊处理逻辑时，你总能获得一个预期的默认值或零值，从而避免潜在的运行时错误，并让代码更加健壮。
		// 这体现了 Protobuf Go 语言生成器在设计上提供的一层抽象和便利。
	)

	res, err := http.Get(u)
	if err != nil {
		return err // PERF:
	}

	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("server returned: %v", res.Status) // PERF:
	}

	bytes, err := io.ReadAll(res.Body)
	if err != nil {
		return fmt.Errorf("reading response body: %v", err) // PERF:
	}

	// NEW:
	// 核心改动：使用 proto.Unmarshal 解码 HTTP 响应体到传入的 pb.Response 对象
	// 远程节点返回的是 Protobuf 编码的二进制数据，需要解码（反序列化）填充到 out
	// proto.Unmarshal 负责解析二进制数据并填充到 'out' 指向的结构体中。
	if err = proto.Unmarshal(bytes, out); err != nil {
		return fmt.Errorf("decoding response body: %v", err)
	}

	return nil // PERF:
}

var _ PeerGetter = (*httpGetter)(nil)

// 总结 http.go 的改动意义：
// http.go 的改动是 GeeCache 实现高效分布式通信的基石。它将底层的 HTTP 请求和响应从简单的文本或原始字节流提升到结构化、高效的 Protobuf 消息。
// - 数据传输效率提升：Protobuf 的二进制编码比传统文本格式（如 JSON）更紧凑，减少了网络传输的数据量，从而提高了传输效率。
// - 编解码速度加快：Protobuf 的编解码过程通常比 JSON 或 XML 更快，降低了 CPU 消耗。
// - 强类型保证：通过 Protobuf 消息，数据在传输过程中是强类型的，减少了因数据格式不匹配导致的错误。
// - 未来扩展性：如果未来需要添加更多请求或响应字段（例如，错误信息、缓存状态等），只需修改 .proto 文件，而无需大幅改动现有的 HTTP 处理逻辑。
