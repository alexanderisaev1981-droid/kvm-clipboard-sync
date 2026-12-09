package main

import (
	"embed"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/atotto/clipboard"
	"github.com/getlantern/systray"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// --- ГЛОБАЛЬНЫЕ НАСТРОЙКИ ---

const (
	appName        = "KVMClipboardSync"
	appVersion     = "1.0.4" // версия релиза; обновляется вместе с тегом на GitHub
	lockPort       = "127.0.0.1:54321"
	syncFileName   = "clipboard_sync.txt"
	configFileName = "settings.txt"
	maxSyncBytes   = 2 * 1024 * 1024 // 2 МБ максимальный размер для синхронизации
	tmpSuffix      = ".tmp-*"        // шаблон os.CreateTemp: '*' заменяется случайным числом
)

// Переменные состояния
var (
	currentDrive = "Z:" // Значение по умолчанию
	driveMutex   sync.RWMutex
	appDir       = "."
	exePath      = ""
)

//go:embed icon.ico
var iconFs embed.FS

// getConfigFilePath возвращает надежный путь к файлу конфигурации рядом с exe
func getConfigFilePath() string {
	return filepath.Join(appDir, configFileName)
}

func initAppDir() {
	if p, err := os.Executable(); err == nil {
		exePath = p
		appDir = filepath.Dir(p)
	}
}

// isDriveAvailable проверяет, существует ли корень диска в системе
func isDriveAvailable(driveLetter string) bool {
	root := driveLetter + `\`
	_, err := os.Stat(root)
	return err == nil
}

// --- УПРАВЛЕНИЕ АВТОЗАПУСКОМ ЧЕРЕЗ РЕЕСТР WINDOWS ---

func isAutoStartEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Run`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()

	val, _, err := k.GetStringValue(appName)
	return err == nil && val != ""
}

func setAutoStart(enable bool) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Run`, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()

	if enable {
		if exePath == "" {
			initAppDir()
		}
		return k.SetStringValue(appName, `"`+exePath+`"`)
	}
	return k.DeleteValue(appName)
}

// --- УВЕДОМЛЕНИЯ В ТРЕЙ ---
//
// getlantern/systray v1.2.2 не предоставляет API для всплывающих уведомлений,
// поэтому Shell_NotifyIconW вызывается напрямую. Библиотека регистрирует иконку
// с жёстко заданными параметрами (класс окна "SystrayClass", uID = 100), что
// позволяет показать balloon на уже существующей иконке, не создавая вторую.

const (
	trayWindowClass = "SystrayClass" // имя класса окна, заданное в systray_windows.go
	trayIconID      = 100            // uID иконки, заданный там же

	// Флаги Win32 для Shell_NotifyIcon и NOTIFYICONDATA
	nimModify = 0x00000001
	nifInfo   = 0x00000010
	niifInfo  = 0x00000001
	niifWarn  = 0x00000002
	niifError = 0x00000003

	// Цикл синхронизации работает раз в секунду, поэтому о длящейся ошибке
	// напоминаем редко — иначе уведомления шли бы непрерывным потоком.
	notifyRepeatDelay = 5 * time.Minute
)

// errTrayWindowNotFound означает, что окно systray не найдено: иконка ещё не
// создана или уже уничтожена.
var errTrayWindowNotFound = errors.New("окно трея SystrayClass не найдено")

// notifyIconData зеркально повторяет Win32-структуру NOTIFYICONDATAW. Порядок и
// размеры полей должны совпадать побайтно, поэтому объявление скопировано из
// systray_windows.go.
type notifyIconData struct {
	Size        uint32
	Wnd         windows.Handle
	ID          uint32
	Flags       uint32
	CallbackMsg uint32
	Icon        windows.Handle
	Tip         [128]uint16
	State       uint32
	StateMask   uint32
	Info        [256]uint16
	Timeout     uint32
	Version     uint32
	InfoTitle   [64]uint16
	InfoFlags   uint32
	GuidItem    windows.GUID
	BalloonIcon windows.Handle
}

var pShellNotifyIcon = windows.NewLazySystemDLL("shell32.dll").NewProc("Shell_NotifyIconW")

// findTrayWindow ищет скрытое окно, которое systray создал для своей иконки.
//
// Перечисление ограничено собственным процессом: имя класса "SystrayClass"
// одинаково у всех приложений на getlantern/systray, поэтому глобальный
// FindWindow мог бы вернуть окно чужой программы, и уведомление повисло бы на
// чужой иконке.
func findTrayWindow() (windows.HWND, error) {
	pid := windows.GetCurrentProcessId()

	var found windows.HWND
	callback := windows.NewCallback(func(hwnd windows.HWND, lParam uintptr) uintptr {
		var wndPID uint32
		if _, err := windows.GetWindowThreadProcessId(hwnd, &wndPID); err != nil || wndPID != pid {
			return 1 // чужое окно — продолжаем перечисление
		}
		var buf [64]uint16
		if n, err := windows.GetClassName(hwnd, &buf[0], int32(len(buf))); err == nil && n > 0 {
			if windows.UTF16ToString(buf[:n]) == trayWindowClass {
				found = hwnd
				return 0 // найдено — останавливаем перечисление
			}
		}
		return 1
	})

	if err := windows.EnumWindows(callback, nil); err != nil {
		return 0, err
	}
	if found == 0 {
		return 0, errTrayWindowNotFound
	}
	return found, nil
}

// copyUTF16 копирует строку в фиксированный UTF-16 буфер Win32-структуры,
// обрезая её по границе и сохраняя завершающий ноль.
func copyUTF16(dst []uint16, src string) {
	if len(dst) == 0 {
		return // иначе utf[:len(dst)-1] дал бы отрицательный индекс
	}
	src = strings.ReplaceAll(src, "\x00", " ") // UTF16FromString не принимает NUL
	utf, err := windows.UTF16FromString(src)
	if err != nil {
		return
	}
	if len(utf) > len(dst) {
		utf = append(utf[:len(dst)-1], 0)
	}
	copy(dst, utf)
}

// showTrayNotification показывает всплывающее уведомление на иконке трея.
//
// В Flags выставляется только NIF_INFO, поэтому уже установленные иконка,
// подсказка и callback-сообщение не затрагиваются.
func showTrayNotification(title, message string, iconFlags uint32) error {
	hwnd, err := findTrayWindow()
	if err != nil {
		return err
	}

	var nid notifyIconData
	nid.Size = uint32(unsafe.Sizeof(nid))
	nid.Wnd = windows.Handle(hwnd)
	nid.ID = trayIconID
	nid.Flags = nifInfo
	nid.InfoFlags = iconFlags
	copyUTF16(nid.Info[:], message)
	copyUTF16(nid.InfoTitle[:], title)

	if res, _, callErr := pShellNotifyIcon.Call(uintptr(nimModify), uintptr(unsafe.Pointer(&nid))); res == 0 {
		return callErr
	}
	return nil
}

// updateTooltip обновляет подсказку иконки, чтобы длящееся состояние было видно
// и без всплывающих окон.
func updateTooltip(status string) {
	systray.SetTooltip(fmt.Sprintf("%s v%s: %s — %s", appName, appVersion, getCurrentDrive(), status))
}

// trayNotifier ограничивает частоту уведомлений и помнит, какие ошибки сейчас
// активны.
//
// Первое возникновение ошибки показывается сразу, повторные — не чаще раза в
// notifyRepeatDelay. Когда ошибка исчезает, показывается уведомление о
// восстановлении, чтобы не приходилось гадать, заработало ли уже.
type trayNotifier struct {
	mu      sync.Mutex
	last    map[string]time.Time
	failing map[string]bool
}

var notifier = &trayNotifier{
	last:    make(map[string]time.Time),
	failing: make(map[string]bool),
}

// fail сообщает об ошибке синхронизации.
func (n *trayNotifier) fail(key, title, message string, iconFlags uint32) {
	n.mu.Lock()
	if n.failing[key] {
		if last, seen := n.last[key]; seen && time.Since(last) < notifyRepeatDelay {
			n.mu.Unlock()
			return
		}
	}
	n.failing[key] = true
	n.last[key] = time.Now()
	broken := len(n.failing)
	n.mu.Unlock()

	updateTooltip(fmt.Sprintf("ошибка (%d): %s", broken, title))
	_ = showTrayNotification(title, message, iconFlags)
}

// ok фиксирует успешную операцию: если ключ до этого был в ошибке, показываем
// уведомление о восстановлении.
func (n *trayNotifier) ok(key, title string) {
	n.mu.Lock()
	if !n.failing[key] {
		n.mu.Unlock()
		return
	}
	delete(n.failing, key)
	delete(n.last, key)
	broken := len(n.failing)
	n.mu.Unlock()

	if broken == 0 {
		updateTooltip("работает")
		_ = showTrayNotification(title+" — восстановлено", "Синхронизация снова работает.", niifInfo)
	} else {
		updateTooltip(fmt.Sprintf("ошибка (%d)", broken))
	}
}

// refreshTooltip перерисовывает подсказку — например, после смены диска в меню,
// когда буква диска в тексте устаревает.
func (n *trayNotifier) refreshTooltip() {
	n.mu.Lock()
	broken := len(n.failing)
	n.mu.Unlock()

	if broken == 0 {
		updateTooltip("работает")
	} else {
		updateTooltip(fmt.Sprintf("ошибка (%d)", broken))
	}
}

func main() {
	initAppDir()

	// 1. ЗАЩИТА ОТ ПОВТОРНОГО ЗАПУСКА
	listener, err := net.Listen("tcp", lockPort)
	if err != nil {
		return
	}
	defer listener.Close()

	// 2. ЗАГРУЗКА НАСТРОЕК
	if data, err := os.ReadFile(getConfigFilePath()); err == nil {
		savedLetter := strings.TrimSpace(string(data))
		if len(savedLetter) == 2 && savedLetter[1] == ':' {
			currentDrive = strings.ToUpper(savedLetter)
		}
	}

	// 3. ЗАПУСК ТРЕЯ
	systray.Run(onReady, onExit)
}

func onReady() {
	iconData, _ := iconFs.ReadFile("icon.ico")
	systray.SetIcon(iconData)
	systray.SetTitle(fmt.Sprintf("%s v%s", appName, appVersion))
	updateTooltip("работает")

	// --- МЕНЮ ВЫБОРА ДИСКА ---
	mDrives := systray.AddMenuItem("Выбрать диск", "Текущий диск: "+currentDrive)

	driveItems := make(map[string]*systray.MenuItem)
	selectCh := make(chan string, 16)

	// Создаем элементы меню для всех букв от C: до Z:
	for i := 'C'; i <= 'Z'; i++ {
		letter := string(i) + ":"
		item := mDrives.AddSubMenuItem(letter, "Использовать диск "+letter)
		driveItems[letter] = item

		if letter == currentDrive {
			item.Check()
		}

		if !isDriveAvailable(letter) && letter != currentDrive {
			item.Hide()
		}

		localLetter := letter
		go func() {
			for range item.ClickedCh {
				selectCh <- localLetter
			}
		}()
	}

	// Функция обновления видимости дисков в меню
	updateDriveMenuVisibility := func() {
		driveMutex.RLock()
		active := currentDrive
		driveMutex.RUnlock()

		for letter, item := range driveItems {
			if isDriveAvailable(letter) || letter == active {
				item.Show()
			} else {
				item.Hide()
			}
		}
	}

	// Пункт меню для ручного пересканирования дисков
	mRefreshDrives := systray.AddMenuItem("Обновить список дисков", "Пересканировать подключенные диски и флешки")
	go func() {
		for range mRefreshDrives.ClickedCh {
			updateDriveMenuVisibility()
		}
	}()

	// Единый диспетчер смены диска
	go func() {
		for chosenLetter := range selectCh {
			driveMutex.Lock()
			currentDrive = chosenLetter
			driveMutex.Unlock()

			// Сохраняем в файл настроек рядом с бинарником
			_ = os.WriteFile(getConfigFilePath(), []byte(chosenLetter), 0644)

			for l, menuItem := range driveItems {
				if l == chosenLetter {
					menuItem.Check()
				} else {
					menuItem.Uncheck()
				}
			}

			mDrives.SetTooltip("Текущий диск: " + chosenLetter)
			notifier.refreshTooltip() // буква диска в подсказке иконки устарела
		}
	}()

	systray.AddSeparator()

	// --- ПУНКТ АВТОЗАПУСКА С WINDOWS ---
	autoStartEnabled := isAutoStartEnabled()
	mAutoStart := systray.AddMenuItemCheckbox("Запускать при старте Windows", "Включить или отключить автозапуск программы", autoStartEnabled)

	go func() {
		for range mAutoStart.ClickedCh {
			if mAutoStart.Checked() {
				if err := setAutoStart(false); err == nil {
					mAutoStart.Uncheck()
				}
			} else {
				if err := setAutoStart(true); err == nil {
					mAutoStart.Check()
				}
			}
		}
	}()

	systray.AddSeparator()

	mQuit := systray.AddMenuItem("Выход", "Закрыть программу")
	go func() {
		<-mQuit.ClickedCh
		systray.Quit()
	}()

	go runSyncLoop()
}

func onExit() {
	// Очистка при выходе
}

// getCurrentDrive возвращает выбранную букву диска под блокировкой чтения
func getCurrentDrive() string {
	driveMutex.RLock()
	defer driveMutex.RUnlock()
	return currentDrive
}

func getFullSyncPath() string {
	return filepath.Join(getCurrentDrive()+`\`, syncFileName)
}

// writeFileAtomic записывает данные так, что целевой файл в любой момент
// содержит либо прежнее содержимое целиком, либо новое целиком — никогда
// частичное.
//
// Это важно именно для KVM-сценария: пользователь переключает тумблер почти
// сразу после копирования, и флешка физически отключается от хоста в
// произвольный момент. Обычный os.WriteFile сначала выполняет O_TRUNC, поэтому
// прерывание оставляет пустой или обрезанный файл, а без fsync данные могут
// остаться в кэше записи Windows и вовсе не дойти до носителя.
func writeFileAtomic(path string, data []byte) error {
	// Временный файл создаётся в том же каталоге: переименование атомарно
	// только в пределах одной файловой системы.
	tmp, err := os.CreateTemp(filepath.Dir(path), syncFileName+tmpSuffix)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()

	// При любом сбое убираем за собой временный файл.
	done := false
	defer func() {
		if !done {
			tmp.Close()
			os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return err
	}
	// File.Sync() на Windows вызывает FlushFileBuffers: байты гарантированно
	// оказываются на физическом носителе ДО того, как файл станет видимым под
	// целевым именем.
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// На Windows os.Rename выполняется через MoveFileEx с флагом
	// MOVEFILE_REPLACE_EXISTING, то есть атомарно подменяет целевой файл.
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}

	done = true
	return nil
}

// cleanupStaleTempFiles удаляет осиротевшие временные файлы, оставшиеся после
// аварийного завершения процесса или физического отключения флешки между
// созданием временного файла и его переименованием.
//
// Их имена отличаются от syncFileName, поэтому цикл синхронизации никогда не
// примет временный файл за полезное содержимое.
func cleanupStaleTempFiles(dir string) {
	matches, err := filepath.Glob(filepath.Join(dir, syncFileName+tmpSuffix))
	if err != nil {
		return
	}
	for _, m := range matches {
		os.Remove(m)
	}
}

func runSyncLoop() {
	lastClipboardContent := ""
	lastFileContent := ""
	cleanedDrive := ""

	for {
		time.Sleep(1 * time.Second)

		currentPath := getFullSyncPath()

		// 1. Проверка доступности диска/папки
		dir := filepath.Dir(currentPath)
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			// Диск пропал — KVM переключён на другой компьютер. Сбрасываем
			// признак уборки, чтобы при возвращении флешки убрать сирот,
			// оставшихся от записи, прерванной этим самым переключением.
			cleanedDrive = ""
			continue
		}

		// 1.1. Однократная уборка осиротевших временных файлов при появлении
		// диска (или после смены диска в меню трея). Флешка в каждый момент
		// времени подключена только к одному компьютеру, поэтому гонки между
		// хостами не возникает — мусор может остаться лишь от прерванной записи.
		if drive := getCurrentDrive(); drive != cleanedDrive {
			cleanupStaleTempFiles(dir)
			cleanedDrive = drive
		}

		// 2. Читаем буфер
		currClip, err := clipboard.ReadAll()
		if err != nil {
			notifier.fail("clip-read", "Буфер обмена недоступен",
				"Синхронизация приостановлена, попытка повторится.\n"+err.Error(), niifError)
			continue
		}
		notifier.ok("clip-read", "Буфер обмена")

		// 3. Читаем файл, если он существует
		var currFile string
		if info, err := os.Stat(currentPath); err == nil {
			// Защита от слишком больших файлов на флешке
			if info.Size() <= maxSyncBytes {
				if fileBytes, err := os.ReadFile(currentPath); err == nil {
					currFile = string(fileBytes)
				}
			}
		}

		// А: Флешка -> Буфер
		if currFile != lastFileContent && currFile != "" && currFile != currClip {
			// Снимки состояния обновляем ТОЛЬКО при успешной записи в буфер.
			// Иначе программа посчитает, что данные из файла уже в буфере, и на
			// следующем тике направление Б запишет устаревшее содержимое буфера
			// обратно на флешку, затерев свежие данные второго компьютера.
			// При ошибке lastFileContent не обновляется -> повтор на следующем тике.
			if err := clipboard.WriteAll(currFile); err == nil {
				lastFileContent = currFile
				lastClipboardContent = currFile
				notifier.ok("clip-write", "Буфер обмена")
			} else {
				notifier.fail("clip-write", "Не удалось записать в буфер обмена",
					"Текст с флешки не перенесён, попытка повторится.\n"+err.Error(), niifError)
			}
			continue
		}

		// Б: Буфер -> Флешка
		if currClip != lastClipboardContent && currClip != "" {
			// Проверка размера текста в буфере обмена (до 2 МБ)
			if len([]byte(currClip)) > maxSyncBytes {
				notifier.fail("oversize", "Текст слишком большой для синхронизации",
					fmt.Sprintf("В буфере %.2f МБ при лимите %d МБ — на флешку ничего не записано.",
						float64(len(currClip))/(1024*1024), maxSyncBytes/(1024*1024)),
					niifWarn)
			} else {
				notifier.ok("oversize", "Размер текста")
				if currClip != currFile {
					// Атомарная запись: целевой файл никогда не бывает обрезанным,
					// а байты гарантированно на носителе до подмены имени. При сбое
					// lastFileContent не обновляется -> повтор на следующем тике.
					if err := writeFileAtomic(currentPath, []byte(currClip)); err == nil {
						lastFileContent = currClip
						notifier.ok("file-write", "Запись на флешку")
					} else {
						notifier.fail("file-write", "Не удалось записать на флешку",
							getCurrentDrive()+" — попытка повторится.\n"+err.Error(), niifError)
					}
				}
			}
			lastClipboardContent = currClip
		}
	}
}
