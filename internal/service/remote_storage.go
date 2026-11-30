package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/studio-b12/gowebdav"
)

// ==================== 远端存储模型 ====================

// 远端存储类型
const (
	RemoteTypeS3     = "s3"
	RemoteTypeWebDAV = "webdav"
)

// BackupTarget 一个远端存储目标。
//
// S3 与 WebDAV 的字段混在一个结构里：前端按 Type 显示不同的表单，
// 后端按 Type 取对应字段。这样配置 JSON 只有一个形状，
// 存 properties 表时不用为两种类型各写一套编解码。
type BackupTarget struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"` // s3 | webdav
	Enabled bool   `json:"enabled"`

	// ---- S3 / S3 兼容（AWS S3、MinIO、阿里云 OSS、腾讯云 COS、R2、七牛…）----
	Endpoint  string `json:"endpoint"`  // 例：s3.example.com 或 https://oss-cn-hangzhou.aliyuncs.com
	Region    string `json:"region"`    // 例：us-east-1（很多兼容实现留空即可）
	Bucket    string `json:"bucket"`    // 桶名
	Prefix    string `json:"prefix"`    // 对象前缀/目录，例：sms-backup
	AccessKey string `json:"accessKey"` // AK
	SecretKey string `json:"secretKey,omitempty"`
	// 注意 tag 不能写 "-"：那样连写进 properties 表都做不到，密钥等于没存。
	// 脱敏交给 View()，返回前统一清空。
	SecretEnc string `json:"secretEnc,omitempty"`
	UseSSL    bool   `json:"useSsl"`
	PathStyle bool   `json:"pathStyle"` // MinIO / 自建网关一般要开

	// ---- WebDAV（Nextcloud、群晖、坚果云、Alist…）----
	URL         string `json:"url"` // 例：https://dav.example.com/remote.php/dav/files/user
	Username    string `json:"username"`
	Password    string `json:"password,omitempty"`
	PasswordEnc string `json:"passwordEnc,omitempty"`

	// HasSecret 只用于回前端：表示库里已存过密钥（前端显示「已保存，留空表示不修改」）
	HasSecret bool `json:"hasSecret,omitempty"`
}

// View 返回可安全下发前端的副本（抹掉密文与明文密钥）
func (t BackupTarget) View() BackupTarget {
	out := t
	out.SecretKey = ""
	out.SecretEnc = ""
	out.Password = ""
	out.PasswordEnc = ""
	out.HasSecret = t.SecretEnc != "" || t.PasswordEnc != ""
	return out
}

// RemoteObject 远端上的一个备份文件
type RemoteObject struct {
	Name         string `json:"name"`
	Size         int64  `json:"size"`
	LastModified int64  `json:"lastModified"` // Unix 毫秒
}

// RemoteStorage 远端存储抽象。三个实现动作就够：上传、列出、下载、删除。
type RemoteStorage interface {
	Upload(ctx context.Context, objectName string, data []byte) error
	List(ctx context.Context) ([]RemoteObject, error)
	Download(ctx context.Context, objectName string) ([]byte, error)
	Delete(ctx context.Context, objectName string) error
	Test(ctx context.Context) error
}

// maxRemoteBackupSize 从远端拉回单个备份包的大小上限（与上传上限一致）
const maxRemoteBackupSize int64 = MaxBackupUploadSize

// newRemoteStorage 按目标类型构造客户端，并把库里存的密文解出来
func newRemoteStorage(target BackupTarget, box *SecretBox) (RemoteStorage, error) {
	switch target.Type {
	case RemoteTypeS3:
		// 明文优先：前端「测试连接」时密钥还没落库，只有 SecretKey 字段
		secret := target.SecretKey
		if secret == "" {
			decrypted, err := box.Decrypt(target.SecretEnc)
			if err != nil {
				return nil, err
			}
			secret = decrypted
		}
		if target.AccessKey == "" || secret == "" {
			return nil, errors.New("S3 目标缺少 AccessKey / SecretKey")
		}
		return newS3Storage(target, secret)
	case RemoteTypeWebDAV:
		password := target.Password
		if password == "" {
			decrypted, err := box.Decrypt(target.PasswordEnc)
			if err != nil {
				return nil, err
			}
			password = decrypted
		}
		if target.URL == "" {
			return nil, errors.New("WebDAV 目标缺少 URL")
		}
		return newWebDAVStorage(target, password)
	default:
		return nil, fmt.Errorf("不支持的存储类型: %s", target.Type)
	}
}

// ==================== S3 / S3 兼容 ====================

type s3Storage struct {
	client *minio.Client
	bucket string
	prefix string
	region string
}

// splitS3Endpoint 把用户填的 endpoint 拆成 minio 要的 host:port + secure 标志。
// 允许两种写法：带 scheme（以 scheme 为准）或不带（用 useSsl 决定）。
func splitS3Endpoint(raw string, useSSL bool) (host string, secure bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false, errors.New("S3 Endpoint 不能为空")
	}
	if strings.Contains(raw, "://") {
		parsed, parseErr := url.Parse(raw)
		if parseErr != nil {
			return "", false, fmt.Errorf("S3 Endpoint 解析失败: %w", parseErr)
		}
		if parsed.Host == "" {
			return "", false, errors.New("S3 Endpoint 缺少主机名")
		}
		return parsed.Host, parsed.Scheme == "https", nil
	}
	return strings.TrimSuffix(raw, "/"), useSSL, nil
}

func newS3Storage(target BackupTarget, secret string) (*s3Storage, error) {
	host, secure, err := splitS3Endpoint(target.Endpoint, target.UseSSL)
	if err != nil {
		return nil, err
	}
	if target.Bucket == "" {
		return nil, errors.New("S3 目标缺少 Bucket")
	}

	lookup := minio.BucketLookupAuto
	if target.PathStyle {
		lookup = minio.BucketLookupPath
	}

	client, err := minio.New(host, &minio.Options{
		Creds:        credentials.NewStaticV4(target.AccessKey, secret, ""),
		Secure:       secure,
		Region:       strings.TrimSpace(target.Region),
		BucketLookup: lookup,
	})
	if err != nil {
		return nil, fmt.Errorf("初始化 S3 客户端失败: %w", err)
	}
	return &s3Storage{
		client: client,
		bucket: target.Bucket,
		prefix: cleanPrefix(target.Prefix),
		region: strings.TrimSpace(target.Region),
	}, nil
}

// ensureBucket 桶不存在就建一个。
// 让用户在控制台先建桶是多余的一步——大多数 S3 兼容存储的 AK 都有建桶权限。
func (s *s3Storage) ensureBucket(ctx context.Context) error {
	exists, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("检查 Bucket %s 失败: %w", s.bucket, err)
	}
	if exists {
		return nil
	}
	if err := s.client.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{Region: s.region}); err != nil {
		return fmt.Errorf("创建 Bucket %s 失败: %w", s.bucket, err)
	}
	return nil
}

func (s *s3Storage) Upload(ctx context.Context, objectName string, data []byte) error {
	if err := s.ensureBucket(ctx); err != nil {
		return err
	}
	_, err := s.client.PutObject(ctx, s.bucket, s.key(objectName), bytes.NewReader(data), int64(len(data)), s.putOptions("application/zip"))
	if err != nil {
		return fmt.Errorf("上传到 S3 失败: %w", err)
	}
	return nil
}

func (s *s3Storage) List(ctx context.Context) ([]RemoteObject, error) {
	objects := make([]RemoteObject, 0, 16)
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: s.listPrefix(), Recursive: true}) {
		if obj.Err != nil {
			return nil, fmt.Errorf("列出 S3 对象失败: %w", obj.Err)
		}
		if !strings.HasSuffix(strings.ToLower(obj.Key), ".zip") {
			continue
		}
		objects = append(objects, RemoteObject{
			Name:         s.trimPrefix(obj.Key),
			Size:         obj.Size,
			LastModified: obj.LastModified.UnixMilli(),
		})
	}
	return objects, nil
}

func (s *s3Storage) Download(ctx context.Context, objectName string) ([]byte, error) {
	object, err := s.client.GetObject(ctx, s.bucket, s.key(objectName), minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("读取 S3 对象失败: %w", err)
	}
	defer object.Close()

	data, err := io.ReadAll(io.LimitReader(object, maxRemoteBackupSize+1))
	if err != nil {
		return nil, fmt.Errorf("读取 S3 对象失败: %w", err)
	}
	if int64(len(data)) > maxRemoteBackupSize {
		return nil, errors.New("远端备份文件超过 512MB 限制")
	}
	return data, nil
}

func (s *s3Storage) Delete(ctx context.Context, objectName string) error {
	if err := s.client.RemoveObject(ctx, s.bucket, s.key(objectName), minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("删除 S3 对象失败: %w", err)
	}
	return nil
}

func (s *s3Storage) Test(ctx context.Context) error {
	if err := s.ensureBucket(ctx); err != nil {
		return fmt.Errorf("连接 S3 失败: %w", err)
	}
	// 再探一次权限：能建桶/能看到桶，不代表能写对象（部分策略只给读）
	probe := s.key(".write-test")
	_, err := s.client.PutObject(ctx, s.bucket, probe, strings.NewReader("ok"), 2, s.putOptions("text/plain"))
	if err != nil {
		return fmt.Errorf("写入测试对象失败（检查 AK/SK 权限）: %w", err)
	}
	if err := s.client.RemoveObject(ctx, s.bucket, probe, minio.RemoveObjectOptions{}); err != nil {
		s.loggerFreeWarn("清理测试对象失败", err)
	}
	return nil
}

// putOptions 统一的上传参数。
//
// DisableContentSha256 必须为 true：默认 minio-go 会用 aws-chunked 流式签名
// （每个分块单独算签名），而部分自建 S3 网关（如 oneoss）只实现单次签名，
// 会对 chunk 签名报 "chunk signature mismatch"。关掉之后改用 UNSIGNED-PAYLOAD
// 一次性发送，兼容性最好——AWS/MinIO/OSS/COS 都接受这种写法。
func (s *s3Storage) putOptions(contentType string) minio.PutObjectOptions {
	return minio.PutObjectOptions{
		ContentType:          contentType,
		DisableContentSha256: true,
	}
}

// loggerFreeWarn 这里没有 logger 字段，测试阶段的清理失败不影响结论，静默忽略
func (s *s3Storage) loggerFreeWarn(string, error) {}

func (s *s3Storage) key(objectName string) string {
	if s.prefix == "" {
		return objectName
	}
	return s.prefix + "/" + objectName
}

func (s *s3Storage) listPrefix() string {
	if s.prefix == "" {
		return ""
	}
	return s.prefix + "/"
}

func (s *s3Storage) trimPrefix(key string) string {
	return strings.TrimPrefix(key, s.listPrefix())
}

// ==================== WebDAV ====================

type webdavStorage struct {
	client *gowebdav.Client
	prefix string
}

func newWebDAVStorage(target BackupTarget, password string) (*webdavStorage, error) {
	base := strings.TrimSpace(target.URL)
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "https://" + base
	}
	client := gowebdav.NewAuthClient(base, &preemptiveBasicAuth{user: target.Username, password: password})
	client.SetTimeout(60 * time.Second)
	return &webdavStorage{client: client, prefix: cleanPrefix(target.Prefix)}, nil
}

// preemptiveBasicAuth 每个请求都直接带 Basic 头。
//
// 为什么不用 gowebdav.NewClient（内部是 NewAutoAuth）：AutoAuth 先发一个不带认证的
// 请求、等 401 + WWW-Authenticate 再协商重发，实测对 Apache mod_dav（bytemark/webdav）
// 协商后仍然 401 —— 请求根本没带上认证。preemptive 方式一次到位，
// 对 Nextcloud / 群晖 / 坚果云 / Apache 这些主流 WebDAV 实现都有效。
// 代价是不支持 Digest-only 的服务端（现代部署基本见不到，且 WebDAV 应走 TLS）。
type preemptiveBasicAuth struct {
	user     string
	password string
}

func (b *preemptiveBasicAuth) NewAuthenticator(body io.Reader) (gowebdav.Authenticator, io.Reader) {
	return b, body
}

func (b *preemptiveBasicAuth) AddAuthenticator(key string, fn gowebdav.AuthFactory) {
	// 单一认证方式，忽略注册（接口要求实现）
}

func (b *preemptiveBasicAuth) Authorize(c *http.Client, rq *http.Request, path string) error {
	rq.SetBasicAuth(b.user, b.password)
	return nil
}

func (b *preemptiveBasicAuth) Verify(c *http.Client, rs *http.Response, path string) (bool, error) {
	if rs.StatusCode == http.StatusUnauthorized {
		return false, gowebdav.NewPathError("Authorize", path, rs.StatusCode)
	}
	return false, nil
}

func (b *preemptiveBasicAuth) Clone() gowebdav.Authenticator { return b }

func (b *preemptiveBasicAuth) Close() error { return nil }

func (s *webdavStorage) dirPath() string {
	return path.Join("/", s.prefix)
}

func (s *webdavStorage) objectPath(objectName string) string {
	return path.Join("/", s.prefix, objectName)
}

func (s *webdavStorage) Upload(ctx context.Context, objectName string, data []byte) error {
	if err := s.ensureDir(); err != nil {
		return err
	}
	if err := s.client.Write(s.objectPath(objectName), data, 0o644); err != nil {
		return fmt.Errorf("上传到 WebDAV 失败: %w", err)
	}
	return nil
}

func (s *webdavStorage) List(ctx context.Context) ([]RemoteObject, error) {
	entries, err := s.client.ReadDir(s.dirPath())
	if err != nil {
		// 目录还没建出来时不算错误，返回空列表
		return []RemoteObject{}, nil
	}
	objects := make([]RemoteObject, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".zip") {
			continue
		}
		objects = append(objects, RemoteObject{
			Name:         entry.Name(),
			Size:         entry.Size(),
			LastModified: entry.ModTime().UnixMilli(),
		})
	}
	return objects, nil
}

func (s *webdavStorage) Download(ctx context.Context, objectName string) ([]byte, error) {
	data, err := s.client.Read(s.objectPath(objectName))
	if err != nil {
		return nil, fmt.Errorf("读取 WebDAV 文件失败: %w", err)
	}
	if int64(len(data)) > maxRemoteBackupSize {
		return nil, errors.New("远端备份文件超过 512MB 限制")
	}
	return data, nil
}

func (s *webdavStorage) Delete(ctx context.Context, objectName string) error {
	if err := s.client.Remove(s.objectPath(objectName)); err != nil {
		return fmt.Errorf("删除 WebDAV 文件失败: %w", err)
	}
	return nil
}

func (s *webdavStorage) Test(ctx context.Context) error {
	if _, err := s.client.Stat("/"); err != nil {
		return fmt.Errorf("连接 WebDAV 失败: %w", err)
	}
	return s.ensureDir()
}

func (s *webdavStorage) ensureDir() error {
	if s.prefix == "" {
		return nil
	}
	if _, err := s.client.Stat(s.dirPath()); err == nil {
		return nil
	}
	if err := s.client.MkdirAll(s.dirPath(), 0o755); err != nil {
		return fmt.Errorf("创建 WebDAV 目录 %s 失败: %w", s.dirPath(), err)
	}
	return nil
}

// ==================== 工具 ====================

// cleanPrefix 统一去掉首尾斜杠，空串表示「桶/目录根部」
func cleanPrefix(raw string) string {
	return strings.Trim(strings.TrimSpace(raw), "/")
}

// writeTempFile 把远端拉回来的数据落到临时文件（Restore 需要一个文件路径）
func writeTempFile(prefix string, data []byte) (string, func(), error) {
	file, err := os.CreateTemp("", prefix)
	if err != nil {
		return "", func() {}, fmt.Errorf("创建临时文件失败: %w", err)
	}
	cleanup := func() {
		_ = file.Close()
		_ = os.Remove(file.Name())
	}
	if _, err := file.Write(data); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("写入临时文件失败: %w", err)
	}
	if err := file.Close(); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("写入临时文件失败: %w", err)
	}
	return file.Name(), cleanup, nil
}
