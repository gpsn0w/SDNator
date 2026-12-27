package main

// Bulgarian is the default language; `--lang en` or SDNATOR_LANG=en gives
// English. The English text is the key, so a missing entry still reads fine.

import (
	"errors"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"syscall"
)

var lang = "bg"

func T(s string) string {
	if lang == "bg" {
		if t, ok := bg[s]; ok {
			return t
		}
	}
	return s
}

func setLang(v string) {
	if strings.HasPrefix(strings.ToLower(v), "en") {
		lang = "en"
	} else if v != "" {
		lang = "bg"
	}
}

// pickLang applies the language setting and removes --lang from the arguments.
func pickLang(args []string) []string {
	setLang(os.Getenv("SDNATOR_LANG"))
	var out []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case (a == "--lang" || a == "-lang") && i+1 < len(args):
			i++
			setLang(args[i])
		case strings.HasPrefix(a, "--lang="):
			setLang(a[7:])
		default:
			out = append(out, a)
		}
	}
	return out
}

var errNoSpace = errors.New("no space left on device")

func isNoSpace(err error) bool {
	return errors.Is(err, errNoSpace) || errors.Is(err, syscall.ENOSPC) ||
		(runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(112)))
}

func errText(err error) string {
	why := ""
	switch {
	case isNoSpace(err):
		why = T("the disk is full")
	case errors.Is(err, fs.ErrPermission):
		why = T("access denied")
	case errors.Is(err, fs.ErrNotExist):
		why = T("no such file or device")
	default:
		return err.Error()
	}
	return why + " (" + err.Error() + ")"
}

const usageEN = `Usage:
  sdnator                          guided mode (recommended)
  sdnator list [--all]             list removable cards (--all: every disk)
  sdnator analyze <card|image>     diagnose why the card is RAW (read-only)
  sdnator image <card> <file.img>  rescue image, resumable  [--retries N] [--fast]
  sdnator recover <card|image>     extract files             [-o DIR] [--deleted] [--carve] [--no-fs] [--types jpg,Videos]
  sdnator repair <card>            fix boot sector / partition table  [--yes] [--backup-dir DIR]
  sdnator undo <card> <backup.bin> put back the sectors a repair has overwritten  [--yes]
  sdnator version

Language: --lang bg | en  (or SDNATOR_LANG=en)
Cards:  Windows \\.\PhysicalDrive2 · macOS /dev/rdisk4 · Linux /dev/sdb, /dev/mmcblk0`

var bg = map[string]string{
	usageEN: `Употреба:
  sdnator                          стъпка по стъпка (препоръчително)
  sdnator list [--all]             показва картите (--all: всички дискове)
  sdnator analyze <карта|образ>    защо картата е RAW (само чете)
  sdnator image <карта> <файл.img> копие на цялата карта, може да се продължи  [--retries N] [--fast]
  sdnator recover <карта|образ>    изважда файловете         [-o ПАПКА] [--deleted] [--carve] [--no-fs] [--types jpg,Видео]
  sdnator repair <карта>           поправя boot сектора / таблицата на дяловете  [--yes] [--backup-dir ПАПКА]
  sdnator undo <карта> <копие.bin> връща секторите, които поправката е сменила  [--yes]
  sdnator version

Език: --lang bg | en  (или SDNATOR_LANG=en)
Карти:  Windows \\.\PhysicalDrive2 · macOS /dev/rdisk4 · Linux /dev/sdb, /dev/mmcblk0`,

	// general
	"   RAW SD card rescue · v%s · Made by gpsn0w & Claude":                               "   Спасяване на RAW SD карти · v%s · Made by gpsn0w & Claude",
	"Raw disk access needs administrator rights. ":                                        "За директен достъп до картата трябват администраторски права. ",
	"Run it again with sudo:  sudo sdnator":                                               "Пусни програмата със sudo:  sudo sdnator",
	"Right-click Terminal / PowerShell → 'Run as administrator', then run sdnator again.": "Десен бутон върху Terminal / PowerShell → „Run as administrator“ и пусни sdnator пак.",
	"Cancelled.": "Прекъснато.",
	"Stopping safely… (press Ctrl+C again to quit at once)":        "Спирам безопасно… (натисни пак Ctrl+C за незабавен изход)",
	"Reading a card directly usually needs administrator rights. ": "Четенето на карта обикновено иска администраторски права. ",
	"the disk is full":                   "дискът е пълен",
	"access denied":                      "отказан достъп",
	"no such file or device":             "няма такъв файл или устройство",
	"cannot get size of %s: %w":          "не мога да разбера размера на %s: %w",
	"no media in the reader (size is 0)": "в четеца няма карта (размерът е 0)",
	"y/N":                                "д/Н",
	"Y/n":                                "Д/н",
	"ETA ":                               "остават ",
	"Type %s %s, or press Enter to skip": "Напиши %s %s, или натисни Enter за отказ",
	"REPAIR":                             "ПОПРАВИ",
	"to apply":                           "за да се запише",
	"to write these changes":             "за да се запишат промените",
	"to write them back":                 "за да ги върна",
	"Output: ":                           "Папка с файловете: ",

	// devices
	"No removable cards found.":                            "Не намирам карта.",
	" Insert the card, or try ":                            " Сложи картата или пробвай ",
	" Insert the card and restart, or pick an image file.": " Сложи картата и пусни програмата пак, или избери файл с образ.",
	"Removable devices":                                    "Карти и външни устройства",
	"Device":                                               "Устройство",
	"Size":                                                 "Размер",
	"Model":                                                "Модел",
	"Bus":                                                  "Връзка",
	"Mounted":                                              "Отворена в",
	"Could not list devices: ":                             "Не мога да изброя устройствата: ",

	// wizard
	"Heads-up": "Внимание",
	"Reading a card directly needs administrator rights.": "За четене на картата трябват администраторски права.",
	"Step 1 · Choose the card":                            "Стъпка 1 · Избери картата",
	"an image file (.img / .dd / .bin)":                   "файл с образ (.img / .dd / .bin)",
	"Number":                                              "Номер",
	"Path to the image file":                              "Път до файла с образа",
	"Step 2 · Where should the rescued files go?":         "Стъпка 2 · Къде да запиша спасените файлове?",
	"Step 3 · Safety copy":                                "Стъпка 3 · Резервно копие",
	"card %s, free space %s":                              "карта %s, свободно място %s",
	"A failing card can die completely while it is being read. Copying it once into an image\nfile and working on the copy is the safest way.": "Повредена карта може да умре напълно, докато се чете. Най-безопасно е да се копира\nведнъж в един файл и после да се работи с копието.",
	"Make a full image of the card first?":                                               "Да направя ли първо пълно копие на картата?",
	"Not enough free space for a full image — working directly on the card (read-only).": "Няма място за пълно копие — работя направо с картата (само чета от нея).",
	"Step 4 · Diagnosis":                                  "Стъпка 4 · Диагноза",
	"Analysing the card…":                                 "Преглеждам картата…",
	"Step 5 · Recover files with their names and folders": "Стъпка 5 · Изваждане на файловете с имената и папките им",
	"Also bring back deleted files?":                      "Да върна ли и изтритите файлове?",
	"Step 5 · Save the camera recordings":                 "Стъпка 5 · Изваждане на записите от камерата",
	"How many of the latest days? (0 = all)":              "Колко от последните дни? (0 = всички)",
	"Also bring back deleted recordings?":                 "Да потърся ли и изтрити записи?",
	"Step 6 · Deep scan":                                  "Стъпка 6 · Дълбоко сканиране",
	"  finds photos, videos and documents by their content, even with no\n  filesystem left (original names are not kept)": "  намира снимки, видео и документи по съдържанието им, дори\n  когато файловата система я няма (без оригиналните имена)",
	"Nothing has been saved so far, so this step is worth it.":                                                             "Досега нищо не е извадено, затова си струва да пуснеш тази стъпка.",
	"Run the deep scan?":    "Да пусна ли дълбокото сканиране?",
	"Done":                  "Готово",
	"Your files are in:":    "Файловете ти са в:",
	"Nothing was recovered": "Нищо не е извадено",
	"No files were saved. Do not format the card and do not write to it.":              "Няма записани файлове. Не форматирай картата и не записвай нищо на нея.",
	"Run it again and choose the deep scan.":                                           "Пусни програмата пак и избери дълбокото сканиране.",
	"Step 7 · Make the card readable again":                                            "Стъпка 7 · Поправка на картата",
	"Only the damaged metadata is rewritten, and the old sectors are backed up first.": "Презаписват се само повредените служебни сектори, а старите се пазят в резервно копие.",
	"None of your files are saved yet. Better skip this and rescue them first.":        "Още нито един файл не е спасен. По-добре пропусни това и първо извади файловете.",

	// imaging and recovery
	"Imaging":                                  "Копиране",
	"Pass 1/2 · fast copy":                     "Минаване 1/2 · бързо копиране",
	"Pass 2/2 · scraping bad areas":            "Минаване 2/2 · повредените места",
	"bad: ":                                    "повредени: ",
	"Resuming the earlier imaging run.":        "Продължавам предишното копиране.",
	"Imaging paused.":                          "Копирането е спряно.",
	" Run the same command again to continue.": " Пусни същата команда, за да продължи.",
	"Image written:":                           "Копието е готово:",
	"%s %s · unreadable: %s":                   "%s %s · нечетими: %s",
	" (%d deleted)":                            " (%d изтрити)",
	"%s: %d files, %s%s":                       "%s: %d файла, %s%s",
	"Files":                                    "Файлове",
	"Deleted":                                  "Изтрити",
	"Carved":                                   "Дълбоко сканиране",
	"Copying":                                  "Копиране",
	"Deep scan":                                "Дълбоко сканиране",
	"%d files (%s)":                            "%d файла (%s)",
	", %d partial":                             ", %d непълни",
	"%d found":                                 "намерени: %d",
	"%d videos":                                "видеа: %d",
	"%d bytes missing":                         "липсват %d байта",
	"broken cluster chain (rest guessed)":      "прекъсната верига (останалото е по предположение)",
	"%d unreadable bytes zero-filled":          "%d нечетими байта са запълнени с нули",
	"The disk is full, so not everything was saved. Free some space or choose a folder on another disk, and run it again.": "Дискът е пълен и не всичко е записано. Освободи място или избери папка на друг диск и пусни пак.",
	"Saving stopped: ": "Записването спря: ",
	"Photos":           "Снимки",
	"Videos":           "Видео",
	"Audio":            "Звук",
	"Documents":        "Документи",
	"Archives":         "Архиви",
	"Other":            "Други",

	// security cameras
	"Camera %d":              "Камера %d",
	"Camera":                 "Камера",
	"Day":                    "Ден",
	"Time":                   "Час",
	"Recordings on the card": "Записи на картата",
	"The camera's index lists no recordings.":                    "В списъка на камерата няма записи.",
	"… and %d more rows with older recordings":                   "… и още %d реда с по-стари записи",
	"Not enough space for everything: ":                          "Няма място за всичко: ",
	"%s needed, %s free. The newest recordings are saved first.": "трябват %s, свободни са %s. Първо записвам най-новите.",
	"no readable video inside":                                   "няма четимо видео",
	"parts of the recording are missing":                         "липсват части от записа",
	"security camera / DVR signature":                            "формат на охранителна камера / DVR",
	"This card is not broken: a security camera or DVR formatted it (%s). Computers cannot open that format, so they call it RAW.": "Картата не е развалена: форматирана е от охранителна камера или DVR (%s). Компютрите не отварят този формат и затова я показват като RAW.",
	"SDNator cannot read this camera format by itself yet. Put the card back in the camera, or try the deep scan.":                 "SDNator още не може да чете формата на тази камера. Върни картата в камерата или пробвай дълбокото сканиране.",
	"Sector 0 was overwritten, but the camera's video index is intact. `sdnator undo` can put sector 0 back from a repair backup.": "Сектор 0 е бил презаписан, но списъкът със записите е цял. Командата `sdnator undo` може да върне сектор 0 от резервното копие на поправката.",

	// diagnosis
	"%s · %s · layout: %s · sector 0: %s":    "%s · %s · подредба: %s · сектор 0: %s",
	"%s at sector %d, %s %s":                 "%s на сектор %d, %s %s",
	"unknown":                                "неизвестна",
	"superfloppy":                            "без дялове",
	"GPT (damaged)":                          "GPT (повредена)",
	"empty (all zeros)":                      "празен (само нули)",
	"MBR partition table":                    "MBR таблица на дяловете",
	"protective MBR":                         "защитен MBR",
	"protective MBR + GPT":                   "защитен MBR + GPT",
	"unrecognised data":                      "непознати данни",
	"FAT12 boot sector (no partition table)": "FAT12 boot сектор (без таблица на дяловете)",
	"FAT16 boot sector (no partition table)": "FAT16 boot сектор (без таблица на дяловете)",
	"FAT32 boot sector (no partition table)": "FAT32 boot сектор (без таблица на дяловете)",
	"exFAT boot sector (no partition table)": "exFAT boot сектор (без таблица на дяловете)",
	"NTFS boot sector (no partition table)":  "NTFS boot сектор (без таблица на дяловете)",
	"boot sector at sector 0":                "boot сектор на сектор 0",
	"partition 1":                            "дял 1",
	"partition 2":                            "дял 2",
	"partition 3":                            "дял 3",
	"partition 4":                            "дял 4",
	"deep scan (boot sector)":                "намерен по boot сектора",
	"deep scan (backup boot sector)":         "намерен по резервния boot сектор",
	"rebuilt from FAT tables":                "възстановен от FAT таблиците",
	"Boot sector at %d found, but its FAT table looks damaged.":                                                                      "Намерих boot сектор на %d, но FAT таблицата му изглежда повредена.",
	"Sector 0 cannot be read — the card itself has read errors.":                                                                     "Сектор 0 не се чете — самата карта дава грешки.",
	"Sector 0 is blank: partition table and boot record are gone.":                                                                   "Сектор 0 е празен: таблицата на дяловете и boot записът ги няма.",
	"Protective MBR found but the GPT header is damaged.":                                                                            "Има защитен MBR, но GPT е повредена.",
	"Partition %d (%s) at sector %d: no readable boot sector (primary and backup).":                                                  "Дял %d (%s) на сектор %d: boot секторът не се чете (нито основният, нито резервният).",
	"Partition %d is healthy, but formatted as %s. This computer may not be able to open it.":                                        "Дял %d е здрав, но е форматиран като %s. Този компютър може да не успее да го отвори.",
	"The card is healthy, but formatted as %s. This computer may not be able to open it.":                                            "Картата е здрава, но е форматирана като %s. Този компютър може да не успее да я отвори.",
	"Sector 0 holds garbage: the partition table is corrupt.":                                                                        "В сектор 0 има непознати данни: няма валидна таблица на дяловете.",
	"%s volume at sector %d: boot sector and backup are intact.":                                                                     "%s дял на сектор %d: boot секторът и копието му са здрави.",
	"%s volume at sector %d: primary boot sector damaged, backup copy is intact → repairable.":                                       "%s дял на сектор %d: основният boot сектор е повреден, резервният е здрав → може да се поправи.",
	"%s volume at sector %d: boot sector intact.":                                                                                    "%s дял на сектор %d: boot секторът е здрав.",
	"%s volume at sector %d: backup boot sector missing.":                                                                            "%s дял на сектор %d: липсва резервният boot сектор.",
	"Scanned the first %d MB for lost boot sectors.":                                                                                 "Претърсих първите %d MB за изгубени boot сектори.",
	"Found a lost %s volume at sector %d via its boot sector. The partition table no longer points to it → repairable.":              "Намерих изгубен %s дял на сектор %d по boot сектора му. Таблицата на дяловете вече не сочи към него → може да се поправи.",
	"Found a lost %s volume at sector %d via its backup copy. The partition table no longer points to it → repairable.":              "Намерих изгубен %s дял на сектор %d по резервното копие. Таблицата на дяловете вече не сочи към него → може да се поправи.",
	"Every boot sector is gone, but both FAT tables survived. Rebuilt the FAT32 geometry (%s clusters, %d directory confirmations).": "Всички boot сектори ги няма, но двете FAT таблици са оцелели. Възстанових FAT32 (клъстери %s, потвърждения от папки: %d).",
	"No filesystem structures found. Use the deep scan to pull photos, videos and documents out by their content.":                   "Няма следи от файлова система. Дълбокото сканиране може да извади снимки, видео и документи по съдържанието им.",
	"NTFS volume: SDNator can restore its boot sector; files are pulled out with the deep scan.":                                     "NTFS дял: SDNator може да върне boot сектора му, а файловете се вадят с дълбокото сканиране.",
	"%s could not be read during analysis — the flash is failing. Image the card before anything else.":                              "%s не се прочетоха при прегледа — паметта на картата умира. Първо направи пълно копие.",

	// repair
	"Restore FAT32 boot sector":                   "Връщане на FAT32 boot сектора",
	"Restore exFAT boot region":                   "Връщане на exFAT boot областта",
	"Restore NTFS boot sector":                    "Връщане на NTFS boot сектора",
	"Rebuild partition table":                     "Нова таблица на дяловете",
	"Rebuild FAT32 boot sector + partition table": "Нов FAT32 boot сектор + таблица на дяловете",
	"Copy the intact backup (sector %d) over the damaged boot sector at sector %d.":    "Копира здравото резервно копие (сектор %d) върху повредения boot сектор на сектор %d.",
	"Copy the 12-sector backup boot region over the damaged main region at sector %d.": "Копира резервната boot област (12 сектора) върху повредената на сектор %d.",
	"Copy the backup boot sector from the end of the volume to sector %d.":             "Копира резервния boot сектор от края на дяла на сектор %d.",
	"%s @ sector %d": "%s на сектор %d",
	"Write a new MBR pointing to the volume(s) found: ":                                              "Записва нов MBR, който сочи към намереното: ",
	"Write a new FAT32 boot sector at sector %d (FAT at %d, %s clusters) and an MBR pointing to it.": "Записва нов FAT32 boot сектор на сектор %d (FAT на %d, клъстери %s) и MBR, който сочи към него.",
	"cannot save backup, nothing written: %w":                                                        "не мога да запиша резервното копие, по картата не е писано: %w",
	"Write failed: ": "Записът не успя: ",
	"Card repaired.": "Картата е поправена.",
	" Eject and re-insert it. Old sectors backed up to ": " Извади я и я сложи пак. Старите сектори са запазени в ",
	"The card kept only part of the changes.":            "Картата запази само част от промените.",
	" Put the old sectors back with:":                    " Върни старите сектори с:",
	"The card did not keep the changes.":                 "Картата не запази промените.",
	" It is exactly as it was before. The card or the reader is most likely locked read-only — copy your data off and replace the card.": " Тя е точно както преди. Най-вероятно картата или четецът са заключени само за четене — извади си данните и смени картата.",
	"Nothing to repair automatically.":                           "Няма какво да се поправи автоматично.",
	"Aborted, nothing written.":                                  "Отказано, нищо не е записано.",
	"this is not a valid repair backup":                          "това не е валидно резервно копие от поправка",
	"the backup is from a bigger card":                           "копието е от по-голяма карта",
	"the backup is from a card of a different size":              "копието е от карта с друг размер",
	"The card already holds the original data. Nothing to undo.": "На картата вече са оригиналните данни. Няма какво да се връща.",
	"Puts %d saved pieces back on %s (backup from %s).":          "Връща %d запазени парчета на %s (копие от %s).",
	"The card is back to how it was before the repair.":          "Картата отново е както преди поправката.",
}
