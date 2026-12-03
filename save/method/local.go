package method

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/sinspired/subs-check-pro/v3/config"
	"github.com/sinspired/subs-check-pro/v3/utils"
)

const (
	outputDirName = "output"
	fileMode      = 0o644
	dirMode       = 0o755
)

// LocalSaver 处理本地文件保存的结构体
type LocalSaver struct {
	BasePath         string
	OutputPath       string
	outputDirLogOnce sync.Once
}

// NewLocalSaver 创建新的本地保存器
func NewLocalSaver() (*LocalSaver, error) {
	basePath := utils.GetExternalStorageDir()
	if basePath == "" {
		return nil, fmt.Errorf("获取可执行文件路径失败")
	}

	var outputPath string

	// 获取配置文件的默认保存位置，兼容移动设备
	defaultConfigDir := filepath.Join(utils.GetPrivateStorageDir(), "config")

	switch {
	case config.GlobalConfig.OutputDir != "":
		// 用户在配置文件中显式设置了输出目录，直接使用
		outputPath = config.GlobalConfig.OutputDir
	case config.GlobalConfig.ConfigDir != "" && config.GlobalConfig.ConfigDir != defaultConfigDir:
		// 用户主动选择了非默认位置的配置文件，输出目录跟随配置文件所在目录。
		// 默认位置（<exe>/config/）保持原有 <exe>/output/ 行为，不破坏现有部署。
		outputPath = filepath.Join(config.GlobalConfig.ConfigDir, outputDirName)
	default:
		outputPath = filepath.Join(basePath, outputDirName)
	}

	return &LocalSaver{
		BasePath:   basePath,
		OutputPath: outputPath,
	}, nil
}

// SaveToLocal 保存配置到本地文件
func SaveToLocal(yamlData []byte, filename string) error {
	saver, err := NewLocalSaver()
	if err != nil {
		return fmt.Errorf("创建本地保存器失败: %w", err)
	}

	return saver.Save(yamlData, filename)
}

// Save 执行保存操作
func (ls *LocalSaver) Save(yamlData []byte, filename string) error {
	// 验证输入参数
	if err := ls.validateInput(yamlData, filename); err != nil {
		return err
	}

	// 确保输出目录存在
	if err := ls.ensureOutputDir(); err != nil {
		return fmt.Errorf("创建输出目录失败: %w", err)
	}

	// 同一个保存器只输出一次保存目录
	ls.outputDirLogOnce.Do(func() {
		slog.Info("本地文件保存目录", "路径", ls.OutputPath)
	})

	// 写入文件
	filePath := filepath.Join(ls.OutputPath, filename)
	if err := os.WriteFile(filePath, yamlData, fileMode); err != nil {
		return fmt.Errorf("本地文件写入失败 [%s]: %w", filename, err)
	}

	slog.Info("本地文件保存成功", "文件", filename)
	return nil
}

// ensureOutputDir 确保输出目录存在
func (ls *LocalSaver) ensureOutputDir() error {
	if _, err := os.Stat(ls.OutputPath); os.IsNotExist(err) {
		if err := os.MkdirAll(ls.OutputPath, dirMode); err != nil {
			return fmt.Errorf("创建目录失败 [%s]: %w", ls.OutputPath, err)
		}
	}
	return nil
}

// validateInput 验证输入参数
func (ls *LocalSaver) validateInput(yamlData []byte, filename string) error {
	if len(yamlData) == 0 {
		return fmt.Errorf("yaml数据为空")
	}

	if filename == "" {
		return fmt.Errorf("filename不能为空")
	}

	// 检查文件名是否包含非法字符
	if filepath.Base(filename) != filename {
		return fmt.Errorf("filename包含非法字符: %s", filename)
	}

	return nil
}
