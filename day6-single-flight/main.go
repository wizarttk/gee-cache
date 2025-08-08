package main

/*
$ curl "http://localhost:9999/api?key=Tom"
630

$ curl "http://localhost:9999/api?key=kkk"
kkk not exist
*/

import (
	"flag"
	"fmt"
	"geecache"
	"log"
	"net/http"
)

// db 模拟了一个“慢速数据库”或外部存储。
// 缓存未命中时，程序会在这里查找并“回源”。
// map[string]string 保持简单，value 是字符串；回源时再转成 []byte。
var db = map[string]string{
	"Tom":  "630",
	"Jack": "589",
	"Sam":  "567",
}

// createGroup 创建缓存分组
// - 命名空间 "scores"：针对不同业务，可用多个 Group。
// - 容量 2<<10 (~2048 bytes)：LRU 缓存的上限，超过会淘汰最老数据。
// - 回调函数：通过 GetterFunc 适配器，把普通函数包装为 Getter，当本地/远程都无命中时调用：
//   - 1. 在控制台打印 [SlowDB] search key X，模拟慢查询。
//   - 2. 查 db，存在返回值字节，不存在返回错误。
func createGroup() *geecache.Group {
	return geecache.NewGroup("scores", 2<<10, geecache.GetterFunc(
		func(key string) ([]byte, error) {
			log.Println("[SlowDB] search key", key)
			if v, ok := db[key]; ok {
				return []byte(v), nil
			}
			return nil, fmt.Errorf("%s not exist", key)
		}))
}

// startCacheServer 启动缓存节点
// addr: 当前节点的地址（含协议和端口），如 "http://localhost:8001"
// addrs: 集群中所有节点的地址列表
// gee: 缓存分组实例
func startCacheServer(addr string, addrs []string, gee *geecache.Group) {
	// 1. 创建 HTTP 连接池 (HTTPPool) 实例
	// HTTPPool 既是 HTTP 服务端，能够接收其他节点的请求
	// 也是 HTTP 客户端，能够向其他节点发起请求
	peers := geecache.NewHTTPPool(addr)
	// 2. 设置对等节点信息，构建一致性哈希环并初始化 HTTP 客户端
	// peers.Set(addrs...) 会执行以下操作：
	// a. 将 addrs 列表中的所有节点地址（包括当前节点自己）添加到内部的一致性哈希算法中。
	//    这样，每个节点都能根据键（key）计算出负责存储该键的节点地址。
	// b. 对于 addrs 中的每个远程节点地址，创建并缓存一个 httpGetter 实例。
	//    httpGetter 实现了 PeerGetter 接口，它是一个 HTTP 客户端，用于向远程节点发送请求，获取缓存数据。
	peers.Set(addrs...)
	// 3. 将 PeerPicker (即 HTTPPool 实例) 注册到 Group 中
	// HTTPPool 实现了 geecache.PeerPicker 接口的 PickPeer 方法。
	// PickPeer 能够根据传入的 key，利用一致性哈希算法，选择出负责该 key 的对等节点（可能是本地节点，也可能是远程节点）。
	// 通过 RegisterPeers 方法，我们告诉 gee.Group，当它本地缓存缺失时，应该使用这个 peers 对象来选择对等节点并获取数据。
	gee.RegisterPeers(peers)

	log.Println("geecache is running at", addr)
	// 4. 启动 HTTP 服务，监听 addr[7:] 端口（去掉前缀"http://"），所有路由交给 peers 处理
	//    peers.ServeHTTP 负责 /_geecache/<group>/<key> 路由
	log.Fatal(http.ListenAndServe(addr[7:], peers))
}

// startAPIServer 函数用于启动一个面向用户的 API 服务
// 这个服务允许客户端通过 HTTP 请求查询缓存数据，不直接参与缓存节点间的内部通信。
//
// apiAddr: API 服务监听的地址，例如 "localhost:9998"。它通常与缓存节点的服务地址不同。
// gee: geecache.Group 实例，这是缓存系统的核心，API 服务通过它来获取数据。
func startAPIServer(apiAddr string, gee *geecache.Group) {
	// 1. 注册 HTTP 请求处理函数
	// http.HandleFunc 用于将特定的 URL 路径（"/api"）与一个处理该路径请求的函数关联起来。
	// 当客户端访问 "http://<apiAddr>/api?group=xxx&key=yyy" 时，下面的匿名函数就会被执行。
	http.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		// 2. 解析客户端请求参数
		// r.URL.Query() 获取 URL 中的查询字符串参数（例如 "?group=scores&key=Tom"）。
		// .Get("key") 从这些参数中提取 "key" 的值。
		key := r.URL.Query().Get("key") // 获取请求的 key 值

		// 3. 核心：通过 GeeCache 的 Group 实例获取缓存数据
		// gee.Get(key) 会触发 GeeCache 的完整查找流程：
		// - 优先从本地 LRU 缓存中查找。
		// - 如果本地没有，且 Group 已注册 PeerPicker（在 startCacheServer 中完成），
		//   会根据一致性哈希判断是否需要从其他对等节点获取。
		// - 如果当前节点是负责该 key 的节点，或者从其他节点获取失败，
		//   则会调用用户定义的 Getter 从原始数据源（例如数据库）加载数据。
		view, err := gee.Get(key)
		// 4. 处理获取结果并发送 HTTP 响应
		if err != nil {
			// 如果获取数据过程中发生错误，返回 HTTP 500 内部服务器错误
			// http.Error 是一个便捷函数，用于发送错误响应头和错误信息。
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return // 结束请求处理
		}

		// 如果成功获取到数据：
		// 设置响应头：Content-Type 为 application/octet-stream，表示响应体是二进制流。
		// 因为 GeeCache 返回的是 ByteView，本质上是字节数据。
		w.Header().Set("Content-Type", "application/octet-stream")
		// 将 ByteView 转换为字节切片并写入 HTTP 响应体，发送给客户端。
		w.Write(view.ByteSlice())
	})

	// 5. 打印 API 服务启动信息
	// 告知用户前端 API 服务正在哪个地址上运行。
	log.Println("fontend server is running at", apiAddr)

	// 6. 启动 HTTP 服务器并监听指定地址
	// http.ListenAndServe 启动一个 HTTP 服务器，并阻塞当前 Goroutine。
	// apiAddr[7:]：截取 "http://" 之后的部分，得到 "host:port" 格式的监听地址。
	// nil：表示不设置默认的 HTTP Handler。我们已经通过 http.HandleFunc 注册了具体的 "/api" 路由处理函数，
	//      Go 默认的 ServeMux 会处理这些注册的路由。
	// log.Fatal(...)：如果 ListenAndServe 返回错误（例如端口被占用），
	//                 log.Fatal 会将错误信息打印到标准错误输出，并立即终止程序。
	log.Fatal(http.ListenAndServe(apiAddr[7:], nil))
}

func main() {
	// 解析命令行参数
	var port int                                             // 储存从命令行解析出来的端口号
	var api bool                                             // 存储从命令行解析出来的，是否启动 API 服务器的标志
	flag.IntVar(&port, "port", 8001, "Geecache server port") // 把命令行参数 -port 绑定到变量 port，默认值为 8001
	flag.BoolVar(&api, "api", false, "Start a api server?")  // 把命令行参数 -api 绑定到变量 api，默认值为 false
	flag.Parse()                                             // 启动解析过程，填充对应变量

	// 定义前端API地址
	apiAddr := "http://localhost:9999"
	// 定义集群中所有缓存节点的地址映射
	addrMap := map[int]string{
		8001: "http://localhost:8001",
		8002: "http://localhost:8002",
		8003: "http://localhost:8003",
	}

	// 将映射中的地址收集到slice，用于一次性哈希注册
	var addrs []string
	for _, v := range addrMap {
		addrs = append(addrs, v)
	}

	// 1. 创建缓存分组
	gee := createGroup()

	// 2. 如果开启api标志，则在后台启动前端 API 服务
	//  监听 apiAddr[7:]（即 localhost:9999），
	//  注册 /api?key= 路由，把请求转给 gee.Get(key)，统一入口给客户端查询。
	if api {
		go startAPIServer(apiAddr, gee)
	}

	// 3. 启动缓存节点服务（阻塞调用）
	startCacheServer(addrMap[port], addrs, gee)
}
