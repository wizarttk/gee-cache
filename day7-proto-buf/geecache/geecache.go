// 它将与 Protobuf 相关的通信细节（构建请求、解析响应）封装到 getFromPeer 辅助方法中。
// 这样，load 方法的核心逻辑（本地查找 -> 远程获取 -> 本地回源）保持不变，无需直接关心 Protobuf 的具体操作。它只需知道 getFromPeer 能够返回它需要的 ByteView 数据。
// 这种封装使得代码更清晰、更易于维护。当未来通信协议或方式改变时，只需修改 getFromPeer 及其依赖（如 http.go）,而 load 函数则不需要变动
/*
       ┌────────────┐
       │  用户调用  │
       │ g.Get(key) │
       └─────┬──────┘
             │
             ▼
  ┌─────────────────────────────┐
  │ 1. 是否在本地缓存中？       │
  │    g.mainCache.get(key)     │
  └─────┬───────────────────────┘
        │是                  │否
        ▼                    ▼
  【直接返回】    ┌───────────────────────────────────┐
                  │ 2. 使用 SingleFlight 避免重复加载 │
                  └─────┬─────────────────────────────┘
                        ▼
              ┌─────────────────────┐
              │3. 是否有注册 Peer？ │
              │ (是否是分布式节点)  │
              └─────┬───────────────┘
                    │否            │是
                    ▼              ▼
     ┌────────────────────┐   ┌───────────────────────┐
     │4. 调用 Getter.Get()│   │4. 远程节点加载数据    │
     └────────┬───────────┘   └──────────┬────────────┘
              │                          ▼
              ▼              ┌─────────────────────────┐
       【返回 []byte】       │  返回远程结果 []byte    │
              ▼              └─────────────────────────┘
     ┌──────────────────────────────────────────────┐
     │5. 封装成 ByteView 并加入缓存                 │
     └──────────────────────────────────────────────┘
                          ▼
             ┌──────────────────────────────┐
             │6. 返回 ByteView 类型给调用者 │
             └──────────────────────────────┘
*/
/*
为什么接口的Get方法用 []byte，而 Group.Get方法 用 ByteView？
  1. Getter 接口中的 Get(key string) ([]byte, error) 是用户定义的数据获取器，只关心最底层的数据；
  2. Group.Get(key string) 返回的是 ByteView，是 geecache 框架中封装后的缓存值类型，含有更多信息（如只读拷贝、字符串视图等）。

  这种设计体现了分层抽象的最佳实践：
    - 用户不需要理解 ByteView，只要返回 []byte；
    - 框架内部处理完数据后，将其封装为 ByteView，以保证缓存数据只读、安全、灵活使用。
*/

package geecache

import (
	"fmt"
	pb "geecache/geecachepb" // NEW:
	"geecache/singleflight"
	"log"
	"sync"
)

type Group struct {
	name      string
	getter    Getter
	mainCache cache
	peers     PeerPicker
	loader    *singleflight.Group
}

type Getter interface {
	Get(key string) ([]byte, error)
}

type GetterFunc func(key string) ([]byte, error)

func (f GetterFunc) Get(key string) ([]byte, error) {
	return f(key)
}

var (
	mu     sync.RWMutex
	groups = make(map[string]*Group)
)

func NewGroup(name string, cacheBytes int64, getter Getter) *Group {
	if getter == nil {
		panic("nil Getter")
	}

	mu.Lock()
	defer mu.Unlock()

	g := &Group{
		name:      name,
		getter:    getter,
		mainCache: cache{cacheBytes: cacheBytes},
		loader:    &singleflight.Group{},
	}
	groups[name] = g
	return g
}

func GetGroup(name string) *Group {
	mu.RLock()
	g := groups[name]
	mu.RUnlock()
	return g
}

func (g *Group) Get(key string) (ByteView, error) {
	if key == "" {
		return ByteView{}, fmt.Errorf("key is required")
	}

	if v, ok := g.mainCache.get(key); ok {
		log.Println("[GeeCache] hit")
		return v, nil
	}

	return g.load(key)
}

func (g *Group) RegisterPeers(peers PeerPicker) {
	if g.peers != nil {
		panic("RegisterPeerPicker called more than once")
	}
	g.peers = peers
}

func (g *Group) load(key string) (value ByteView, err error) {
	viewi, err := g.loader.Do(key, func() (interface{}, error) {
		if g.peers != nil {
			if peer, ok := g.peers.PickPeer(key); ok {
				// 尝试从远程节点获取数据，load 函数将 Protobuf 交互细节委托给 getFromPeer
				if value, err = g.getFromPeer(peer, key); err == nil {
					return value, nil
				}
				log.Println("[GeeCache] Failed to get from peer", err)
			}
		}

		return g.getLocally(key)
	})

	if err == nil {
		return viewi.(ByteView), nil
	}

	return
}

func (g *Group) getLocally(key string) (ByteView, error) {
	bytes, err := g.getter.Get(key)
	if err != nil {
		return ByteView{}, err
	}

	value := ByteView{b: cloneBytes(bytes)}
	g.populateCache(key, value)
	return value, nil
}

func (g *Group) populateCache(key string, value ByteView) {
	g.mainCache.add(key, value)
}

// PERF:
// getFromPeer方法 使用选定的 PeerGetter 从远程节点获取数据
// 这个方法负责构建 Protobuf Request，调用 PeerGetter 的 Get 方法，并解析 Protobuf Response
func (g *Group) getFromPeer(peer PeerGetter, key string) (ByteView, error) {
	// 1. 创建 Protobuf Request 消息实例
	//    填充 Request 的 Group 和 Key 字段，这与 HTTP 请求 URL 的 group 和 key 相对应，
	//    这些字段将通过网络发送给远程节点
	req := &pb.Request{
		Group: g.name,
		Key:   key,
	}

	// 2. 创建一个 Protobuf Response 消息实例，用于接收远程节点的响应
	//    这个 Response 对象会作为指针传入 PeerGetter.Get 方法，由其填充数据
	res := &pb.Response{}

	// 3. 调用传入的 PeerGetter 实例的 Get 方法
	//    具体的实现（例如 http.go 中的 httpGetter.Get）会负责发起 HTTP 请求和 Protobuf 编解码。
	err := peer.Get(req, res)
	if err != nil {
		return ByteView{}, err
	}

	// 4. 从填充好的 Protobuf Response 消息中提取实际的缓存值（[]byte类型）
	//    然后将这个 []byte 封装成 GeeCache 内部使用的 ByteView 类型
	return ByteView{b: res.Value}, nil // 推荐是哟个 res.GetValue() 以增加健壮性
}
