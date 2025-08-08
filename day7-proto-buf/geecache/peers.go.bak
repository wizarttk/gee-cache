// peers.go 的改动是整个系统向 Prtobuf 驱动的分布式通信转型的号角。
// 在接口层面确立了未来节点间通信将使用 Protobuf 消息。
// 这意味着任何实现 PeerGetter 接口的组件，都必须遵循这个新的契约，使用 Protobuf 来打包请求和解析响应
// 他为http.go中客户端（httpGetter）和服务端（ServeHTTP）的具体实现铺平了道路，
// 让它们能够真正地利用 protobuf 进行高效的数据交换。
package geecache

import pb "geecache/geecachepb" // NEW:

type PeerPicker interface {
	PickPeer(key string) (PeerGetter, bool)
}

// PERF:
type PeerGetter interface {
	// Get 方法：
	// in *pb.Request：现在接收一个指向 Protobuf Request 消息的指针。
	//    这个 Request 消息包含了需要查询的 group 和 key。
	// out *pb.Response：现在接收一个指向 Protobuf Response 消息的指针。
	//    Get 方法会将从远程节点获取到的数据（通常是缓存值）填充到这个 Response 消息中。
	// error：返回可能发生的错误。
	Get(in *pb.Request, out *pb.Response) error
}

// 将 *pb.Response 作为 peers.go 中 Get 方法的入参，是为了优化性能和内存管理。
// 这种设计模式的优势在于：
// - 内存复用：避免每次调用都分配新对象，减少了不必要的内存开销。
// - 降低 GC 压力：内存复用直接降低了 Go 垃圾回收器的负担，提升了系统在高并发场景下的吞吐量和响应速度。
// - 遵循惯例：它与 Protobuf 的反序列化机制 (proto.Unmarshal) 以及 Go 语言标准库和主流 RPC 框架的 API 设计理念保持一致。
