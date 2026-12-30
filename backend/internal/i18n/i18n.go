// Package i18n holds the hub's localized copy for notifications the hub
// composes itself (device alerts, alert-type labels and automatic automation
// run summaries). The app reports its language to the hub; these catalogs keep
// the hub's own templates in the same nine locales the app ships.
package i18n

import "strings"

// Messages is the full set of hub-composed notification copy for one locale.
// Templates use fmt.Sprintf verbs; the field names say what each one renders.
type Messages struct {
	CatMotionLabel    string
	CatMotionPush     string
	CatContactLabel   string
	CatContactPush    string
	CatDoorbellLabel  string
	CatDoorbellPush   string
	CatLeakLabel      string
	CatLeakPush       string
	CatSmokeLabel     string
	CatSmokePush      string
	CatGasLabel       string
	CatGasPush        string
	CatAlarmLabel     string
	CatAlarmPush      string
	CatBatteryLabel   string
	CatBatteryPush    string
	CatOccupancyLabel string
	CatOccupancyPush  string
	CatUnlockedLabel  string
	CatUnlockedPush   string

	Started        string
	Finished       string
	Completed      string
	Failed         string
	Manual         string
	Scheduled      string
	Sunrise        string
	Sunset         string
	EveryoneLeft   string
	SomeoneArrived string

	TriggerMotionOn     string
	TriggerMotionOff    string
	TriggerContactOpen  string
	TriggerContactClose string
	TriggerOn           string
	TriggerOff          string
	TriggerLocked       string
	TriggerUnlocked     string
	TriggerDoorbell     string
	TriggerGeneric      string

	ActionClosed        string
	ActionOpened        string
	ActionTurnedOn      string
	ActionTurnedOff     string
	ActionLocked        string
	ActionUnlocked      string
	ActionTurnedOnAt    string
	ActionSetPosition   string
	ActionSetBrightness string
	ActionSetTemp       string
	ActionSetColorTemp  string
	ActionPrivacyOn     string
	ActionPrivacyOff    string
	ActionSetGeneric    string
	ActionSetMulti      string
	ActionMore          string
	ListSeparator       string
}

var catalogs = map[string]*Messages{
	"en": {
		CatMotionLabel: "Motion detected", CatMotionPush: "Motion",
		CatContactLabel: "Door or window opened", CatContactPush: "Opened",
		CatDoorbellLabel: "Doorbell ringing", CatDoorbellPush: "Doorbell",
		CatLeakLabel: "Water leak detected", CatLeakPush: "Water leak",
		CatSmokeLabel: "Smoke detected", CatSmokePush: "Smoke",
		CatGasLabel: "Gas detected", CatGasPush: "Gas",
		CatAlarmLabel: "Security alarm triggered", CatAlarmPush: "Alarm",
		CatBatteryLabel: "Low battery", CatBatteryPush: "Low battery",
		CatOccupancyLabel: "Occupancy detected", CatOccupancyPush: "Occupied",
		CatUnlockedLabel: "Door unlocked", CatUnlockedPush: "Unlocked",

		Started: "Started", Finished: "Finished", Completed: "Completed",
		Failed: "Failed: %s", Manual: "Run manually", Scheduled: "Scheduled",
		Sunrise: "At sunrise", Sunset: "At sunset",
		EveryoneLeft: "Everyone left", SomeoneArrived: "Someone arrived",

		TriggerMotionOn: "%s detected motion", TriggerMotionOff: "%s motion cleared",
		TriggerContactOpen: "%s opened", TriggerContactClose: "%s closed",
		TriggerOn: "%s turned on", TriggerOff: "%s turned off",
		TriggerLocked: "%s locked", TriggerUnlocked: "%s unlocked",
		TriggerDoorbell: "%s rang", TriggerGeneric: "%s: %s %s",

		ActionClosed: "Closed %s", ActionOpened: "Opened %s",
		ActionTurnedOn: "Turned on %s", ActionTurnedOff: "Turned off %s",
		ActionLocked: "Locked %s", ActionUnlocked: "Unlocked %s",
		ActionTurnedOnAt:    "Turned on %s at %s%%",
		ActionSetPosition:   "Set %s to %s%%",
		ActionSetBrightness: "Set %s brightness to %s%%",
		ActionSetTemp:       "Set %s to %s°C",
		ActionSetColorTemp:  "Set %s color temp to %sK",
		ActionPrivacyOn:     "Enabled %s privacy mode",
		ActionPrivacyOff:    "Disabled %s privacy mode",
		ActionSetGeneric:    "Set %s %s to %s",
		ActionSetMulti:      "Set %s: %s",
		ActionMore:          "+%d more",
		ListSeparator:       ", ",
	},
	"it": {
		CatMotionLabel: "Movimento rilevato", CatMotionPush: "Movimento",
		CatContactLabel: "Porta o finestra aperta", CatContactPush: "Aperto",
		CatDoorbellLabel: "Campanello in suoneria", CatDoorbellPush: "Campanello",
		CatLeakLabel: "Perdita d'acqua rilevata", CatLeakPush: "Perdita d'acqua",
		CatSmokeLabel: "Fumo rilevato", CatSmokePush: "Fumo",
		CatGasLabel: "Gas rilevato", CatGasPush: "Gas",
		CatAlarmLabel: "Allarme di sicurezza attivato", CatAlarmPush: "Allarme",
		CatBatteryLabel: "Batteria scarica", CatBatteryPush: "Batteria scarica",
		CatOccupancyLabel: "Presenza rilevata", CatOccupancyPush: "Presenza",
		CatUnlockedLabel: "Porta sbloccata", CatUnlockedPush: "Sbloccata",

		Started: "Avviata", Finished: "Terminata", Completed: "Completata",
		Failed: "Non riuscita: %s", Manual: "Esecuzione manuale", Scheduled: "Pianificata",
		Sunrise: "All'alba", Sunset: "Al tramonto",
		EveryoneLeft: "Nessuno in casa", SomeoneArrived: "Qualcuno è arrivato",

		TriggerMotionOn: "%s ha rilevato movimento", TriggerMotionOff: "%s: movimento cessato",
		TriggerContactOpen: "%s: apertura", TriggerContactClose: "%s: chiusura",
		TriggerOn: "%s: acceso", TriggerOff: "%s: spento",
		TriggerLocked: "%s: bloccato", TriggerUnlocked: "%s: sbloccato",
		TriggerDoorbell: "%s ha suonato", TriggerGeneric: "%s: %s %s",

		ActionClosed: "Chiuso: %s", ActionOpened: "Aperto: %s",
		ActionTurnedOn: "Acceso: %s", ActionTurnedOff: "Spento: %s",
		ActionLocked: "Bloccato: %s", ActionUnlocked: "Sbloccato: %s",
		ActionTurnedOnAt:    "Acceso: %s al %s%%",
		ActionSetPosition:   "Impostato: %s → %s%%",
		ActionSetBrightness: "Impostato %s: luminosità %s%%",
		ActionSetTemp:       "Impostato %s: temperatura %s°C",
		ActionSetColorTemp:  "Impostato %s: temperatura colore %sK",
		ActionPrivacyOn:     "Privacy attivata: %s",
		ActionPrivacyOff:    "Privacy disattivata: %s",
		ActionSetGeneric:    "Impostato %s: %s = %s",
		ActionSetMulti:      "Impostato %s: %s",
		ActionMore:          "+%d altri",
		ListSeparator:       ", ",
	},
	"de": {
		CatMotionLabel: "Bewegung erkannt", CatMotionPush: "Bewegung",
		CatContactLabel: "Tür oder Fenster geöffnet", CatContactPush: "Geöffnet",
		CatDoorbellLabel: "Türklingel läutet", CatDoorbellPush: "Türklingel",
		CatLeakLabel: "Wasserleck erkannt", CatLeakPush: "Wasserleck",
		CatSmokeLabel: "Rauch erkannt", CatSmokePush: "Rauch",
		CatGasLabel: "Gas erkannt", CatGasPush: "Gas",
		CatAlarmLabel: "Einbruchalarm ausgelöst", CatAlarmPush: "Alarm",
		CatBatteryLabel: "Batterie schwach", CatBatteryPush: "Batterie schwach",
		CatOccupancyLabel: "Anwesenheit erkannt", CatOccupancyPush: "Anwesenheit",
		CatUnlockedLabel: "Tür entriegelt", CatUnlockedPush: "Entriegelt",

		Started: "Gestartet", Finished: "Beendet", Completed: "Abgeschlossen",
		Failed: "Fehlgeschlagen: %s", Manual: "Manuell ausgeführt", Scheduled: "Geplant",
		Sunrise: "Bei Sonnenaufgang", Sunset: "Bei Sonnenuntergang",
		EveryoneLeft: "Niemand zu Hause", SomeoneArrived: "Jemand ist angekommen",

		TriggerMotionOn: "%s hat Bewegung erkannt", TriggerMotionOff: "%s: Bewegung beendet",
		TriggerContactOpen: "%s geöffnet", TriggerContactClose: "%s geschlossen",
		TriggerOn: "%s eingeschaltet", TriggerOff: "%s ausgeschaltet",
		TriggerLocked: "%s verriegelt", TriggerUnlocked: "%s entriegelt",
		TriggerDoorbell: "%s hat geklingelt", TriggerGeneric: "%s: %s %s",

		ActionClosed: "Geschlossen: %s", ActionOpened: "Geöffnet: %s",
		ActionTurnedOn: "Eingeschaltet: %s", ActionTurnedOff: "Ausgeschaltet: %s",
		ActionLocked: "Verriegelt: %s", ActionUnlocked: "Entriegelt: %s",
		ActionTurnedOnAt:    "Eingeschaltet: %s bei %s%%",
		ActionSetPosition:   "Position von %s auf %s%% gesetzt",
		ActionSetBrightness: "Helligkeit von %s auf %s%% gesetzt",
		ActionSetTemp:       "Temperatur von %s auf %s°C gesetzt",
		ActionSetColorTemp:  "Farbtemperatur von %s auf %sK gesetzt",
		ActionPrivacyOn:     "Datenschutzmodus aktiviert: %s",
		ActionPrivacyOff:    "Datenschutzmodus deaktiviert: %s",
		ActionSetGeneric:    "%s: %s auf %s gesetzt",
		ActionSetMulti:      "%s: %s",
		ActionMore:          "+%d weitere",
		ListSeparator:       ", ",
	},
	"es": {
		CatMotionLabel: "Movimiento detectado", CatMotionPush: "Movimiento",
		CatContactLabel: "Puerta o ventana abierta", CatContactPush: "Abierta",
		CatDoorbellLabel: "Timbre sonando", CatDoorbellPush: "Timbre",
		CatLeakLabel: "Fuga de agua detectada", CatLeakPush: "Fuga de agua",
		CatSmokeLabel: "Humo detectado", CatSmokePush: "Humo",
		CatGasLabel: "Gas detectado", CatGasPush: "Gas",
		CatAlarmLabel: "Alarma de seguridad activada", CatAlarmPush: "Alarma",
		CatBatteryLabel: "Batería baja", CatBatteryPush: "Batería baja",
		CatOccupancyLabel: "Presencia detectada", CatOccupancyPush: "Presencia",
		CatUnlockedLabel: "Puerta desbloqueada", CatUnlockedPush: "Desbloqueada",

		Started: "Iniciada", Finished: "Finalizada", Completed: "Completada",
		Failed: "Error: %s", Manual: "Ejecución manual", Scheduled: "Programada",
		Sunrise: "Al amanecer", Sunset: "Al atardecer",
		EveryoneLeft: "Nadie en casa", SomeoneArrived: "Alguien ha llegado",

		TriggerMotionOn: "%s ha detectado movimiento", TriggerMotionOff: "%s: movimiento finalizado",
		TriggerContactOpen: "%s se ha abierto", TriggerContactClose: "%s se ha cerrado",
		TriggerOn: "%s se ha encendido", TriggerOff: "%s se ha apagado",
		TriggerLocked: "%s se ha bloqueado", TriggerUnlocked: "%s se ha desbloqueado",
		TriggerDoorbell: "%s ha sonado", TriggerGeneric: "%s: %s %s",

		ActionClosed: "Cerrado: %s", ActionOpened: "Abierto: %s",
		ActionTurnedOn: "Encendido: %s", ActionTurnedOff: "Apagado: %s",
		ActionLocked: "Bloqueado: %s", ActionUnlocked: "Desbloqueado: %s",
		ActionTurnedOnAt:    "Encendido: %s al %s%%",
		ActionSetPosition:   "Posición de %s ajustada al %s%%",
		ActionSetBrightness: "Brillo de %s ajustado al %s%%",
		ActionSetTemp:       "Temperatura de %s ajustada a %s°C",
		ActionSetColorTemp:  "Temperatura de color de %s ajustada a %sK",
		ActionPrivacyOn:     "Modo privacidad activado: %s",
		ActionPrivacyOff:    "Modo privacidad desactivado: %s",
		ActionSetGeneric:    "%s: %s ajustado a %s",
		ActionSetMulti:      "%s: %s",
		ActionMore:          "+%d más",
		ListSeparator:       ", ",
	},
	"fr": {
		CatMotionLabel: "Mouvement détecté", CatMotionPush: "Mouvement",
		CatContactLabel: "Porte ou fenêtre ouverte", CatContactPush: "Ouverte",
		CatDoorbellLabel: "Sonnette retentit", CatDoorbellPush: "Sonnette",
		CatLeakLabel: "Fuite d'eau détectée", CatLeakPush: "Fuite d'eau",
		CatSmokeLabel: "Fumée détectée", CatSmokePush: "Fumée",
		CatGasLabel: "Gaz détecté", CatGasPush: "Gaz",
		CatAlarmLabel: "Alarme de sécurité déclenchée", CatAlarmPush: "Alarme",
		CatBatteryLabel: "Batterie faible", CatBatteryPush: "Batterie faible",
		CatOccupancyLabel: "Présence détectée", CatOccupancyPush: "Présence",
		CatUnlockedLabel: "Porte déverrouillée", CatUnlockedPush: "Déverrouillée",

		Started: "Démarrée", Finished: "Terminée", Completed: "Terminée",
		Failed: "Échec : %s", Manual: "Exécution manuelle", Scheduled: "Planifiée",
		Sunrise: "Au lever du soleil", Sunset: "Au coucher du soleil",
		EveryoneLeft: "Personne à la maison", SomeoneArrived: "Quelqu'un est arrivé",

		TriggerMotionOn: "%s a détecté un mouvement", TriggerMotionOff: "%s : mouvement terminé",
		TriggerContactOpen: "%s s'est ouvert", TriggerContactClose: "%s s'est fermé",
		TriggerOn: "%s s'est allumé", TriggerOff: "%s s'est éteint",
		TriggerLocked: "%s s'est verrouillé", TriggerUnlocked: "%s s'est déverrouillé",
		TriggerDoorbell: "%s a sonné", TriggerGeneric: "%s : %s %s",

		ActionClosed: "Fermé : %s", ActionOpened: "Ouvert : %s",
		ActionTurnedOn: "Allumé : %s", ActionTurnedOff: "Éteint : %s",
		ActionLocked: "Verrouillé : %s", ActionUnlocked: "Déverrouillé : %s",
		ActionTurnedOnAt:    "Allumé : %s à %s%%",
		ActionSetPosition:   "Position de %s réglée à %s%%",
		ActionSetBrightness: "Luminosité de %s réglée à %s%%",
		ActionSetTemp:       "Température de %s réglée à %s°C",
		ActionSetColorTemp:  "Température de couleur de %s réglée à %sK",
		ActionPrivacyOn:     "Mode confidentialité activé : %s",
		ActionPrivacyOff:    "Mode confidentialité désactivé : %s",
		ActionSetGeneric:    "%s : %s réglé à %s",
		ActionSetMulti:      "%s : %s",
		ActionMore:          "+%d de plus",
		ListSeparator:       ", ",
	},
	"nl": {
		CatMotionLabel: "Beweging gedetecteerd", CatMotionPush: "Beweging",
		CatContactLabel: "Deur of raam geopend", CatContactPush: "Geopend",
		CatDoorbellLabel: "Deurbel gaat", CatDoorbellPush: "Deurbel",
		CatLeakLabel: "Waterlek gedetecteerd", CatLeakPush: "Waterlek",
		CatSmokeLabel: "Rook gedetecteerd", CatSmokePush: "Rook",
		CatGasLabel: "Gas gedetecteerd", CatGasPush: "Gas",
		CatAlarmLabel: "Beveiligingsalarm geactiveerd", CatAlarmPush: "Alarm",
		CatBatteryLabel: "Batterij bijna leeg", CatBatteryPush: "Batterij bijna leeg",
		CatOccupancyLabel: "Aanwezigheid gedetecteerd", CatOccupancyPush: "Aanwezigheid",
		CatUnlockedLabel: "Deur ontgrendeld", CatUnlockedPush: "Ontgrendeld",

		Started: "Gestart", Finished: "Afgerond", Completed: "Voltooid",
		Failed: "Mislukt: %s", Manual: "Handmatig uitgevoerd", Scheduled: "Gepland",
		Sunrise: "Bij zonsopgang", Sunset: "Bij zonsondergang",
		EveryoneLeft: "Niemand thuis", SomeoneArrived: "Iemand is thuisgekomen",

		TriggerMotionOn: "%s heeft beweging gedetecteerd", TriggerMotionOff: "%s: beweging gestopt",
		TriggerContactOpen: "%s is geopend", TriggerContactClose: "%s is gesloten",
		TriggerOn: "%s is aangezet", TriggerOff: "%s is uitgezet",
		TriggerLocked: "%s is vergrendeld", TriggerUnlocked: "%s is ontgrendeld",
		TriggerDoorbell: "%s gaat af", TriggerGeneric: "%s: %s %s",

		ActionClosed: "Gesloten: %s", ActionOpened: "Geopend: %s",
		ActionTurnedOn: "Aangezet: %s", ActionTurnedOff: "Uitgezet: %s",
		ActionLocked: "Vergrendeld: %s", ActionUnlocked: "Ontgrendeld: %s",
		ActionTurnedOnAt:    "Aangezet: %s op %s%%",
		ActionSetPosition:   "Positie van %s ingesteld op %s%%",
		ActionSetBrightness: "Helderheid van %s ingesteld op %s%%",
		ActionSetTemp:       "Temperatuur van %s ingesteld op %s°C",
		ActionSetColorTemp:  "Kleurtemperatuur van %s ingesteld op %sK",
		ActionPrivacyOn:     "Privacymodus ingeschakeld: %s",
		ActionPrivacyOff:    "Privacymodus uitgeschakeld: %s",
		ActionSetGeneric:    "%s: %s ingesteld op %s",
		ActionSetMulti:      "%s: %s",
		ActionMore:          "+%d meer",
		ListSeparator:       ", ",
	},
	"ru": {
		CatMotionLabel: "Обнаружено движение", CatMotionPush: "Движение",
		CatContactLabel: "Открыта дверь или окно", CatContactPush: "Открыто",
		CatDoorbellLabel: "Звонок в дверь", CatDoorbellPush: "Звонок",
		CatLeakLabel: "Обнаружена утечка воды", CatLeakPush: "Утечка воды",
		CatSmokeLabel: "Обнаружен дым", CatSmokePush: "Дым",
		CatGasLabel: "Обнаружен газ", CatGasPush: "Газ",
		CatAlarmLabel: "Сработала охранная сигнализация", CatAlarmPush: "Сигнализация",
		CatBatteryLabel: "Низкий заряд батареи", CatBatteryPush: "Низкий заряд",
		CatOccupancyLabel: "Обнаружено присутствие", CatOccupancyPush: "Присутствие",
		CatUnlockedLabel: "Дверь разблокирована", CatUnlockedPush: "Разблокировано",

		Started: "Запущено", Finished: "Завершено", Completed: "Выполнено",
		Failed: "Ошибка: %s", Manual: "Запуск вручную", Scheduled: "По расписанию",
		Sunrise: "На рассвете", Sunset: "На закате",
		EveryoneLeft: "Никого нет дома", SomeoneArrived: "Кто-то пришёл",

		TriggerMotionOn: "%s: обнаружено движение", TriggerMotionOff: "%s: движение прекратилось",
		TriggerContactOpen: "%s: открыто", TriggerContactClose: "%s: закрыто",
		TriggerOn: "%s: включено", TriggerOff: "%s: выключено",
		TriggerLocked: "%s: заблокировано", TriggerUnlocked: "%s: разблокировано",
		TriggerDoorbell: "%s: звонок", TriggerGeneric: "%s: %s %s",

		ActionClosed: "Закрыто: %s", ActionOpened: "Открыто: %s",
		ActionTurnedOn: "Включено: %s", ActionTurnedOff: "Выключено: %s",
		ActionLocked: "Заблокировано: %s", ActionUnlocked: "Разблокировано: %s",
		ActionTurnedOnAt:    "Включено: %s на %s%%",
		ActionSetPosition:   "Позиция %s установлена на %s%%",
		ActionSetBrightness: "Яркость %s установлена на %s%%",
		ActionSetTemp:       "Температура %s установлена на %s°C",
		ActionSetColorTemp:  "Цветовая температура %s установлена на %sK",
		ActionPrivacyOn:     "Режим приватности включён: %s",
		ActionPrivacyOff:    "Режим приватности выключен: %s",
		ActionSetGeneric:    "%s: %s установлено в %s",
		ActionSetMulti:      "%s: %s",
		ActionMore:          "ещё +%d",
		ListSeparator:       ", ",
	},
	"ja": {
		CatMotionLabel: "動きを検知", CatMotionPush: "動き",
		CatContactLabel: "ドアまたは窓が開きました", CatContactPush: "開いた",
		CatDoorbellLabel: "ドアホンが鳴っています", CatDoorbellPush: "ドアホン",
		CatLeakLabel: "水漏れを検知", CatLeakPush: "水漏れ",
		CatSmokeLabel: "煙を検知", CatSmokePush: "煙",
		CatGasLabel: "ガスを検知", CatGasPush: "ガス",
		CatAlarmLabel: "セキュリティアラームが作動", CatAlarmPush: "アラーム",
		CatBatteryLabel: "バッテリー残量低下", CatBatteryPush: "バッテリー低下",
		CatOccupancyLabel: "在室を検知", CatOccupancyPush: "在室",
		CatUnlockedLabel: "ドアのロックが解除されました", CatUnlockedPush: "ロック解除",

		Started: "開始", Finished: "終了", Completed: "完了",
		Failed: "失敗: %s", Manual: "手動実行", Scheduled: "予約実行",
		Sunrise: "日の出", Sunset: "日の入り",
		EveryoneLeft: "全員が外出", SomeoneArrived: "誰かが帰宅しました",

		TriggerMotionOn: "%s で動きを検知しました", TriggerMotionOff: "%s の動きが止まりました",
		TriggerContactOpen: "%s が開きました", TriggerContactClose: "%s が閉まりました",
		TriggerOn: "%s がオンになりました", TriggerOff: "%s がオフになりました",
		TriggerLocked: "%s が施錠されました", TriggerUnlocked: "%s のロックが解除されました",
		TriggerDoorbell: "%s が鳴りました", TriggerGeneric: "%s: %s %s",

		ActionClosed: "%s を閉めました", ActionOpened: "%s を開けました",
		ActionTurnedOn: "%s をオンにしました", ActionTurnedOff: "%s をオフにしました",
		ActionLocked: "%s を施錠しました", ActionUnlocked: "%s のロックを解除しました",
		ActionTurnedOnAt:    "%s をオンにしました（%s%%）",
		ActionSetPosition:   "%s を %s%% に設定しました",
		ActionSetBrightness: "%s の明るさを %s%% に設定しました",
		ActionSetTemp:       "%s を %s°C に設定しました",
		ActionSetColorTemp:  "%s の色温度を %sK に設定しました",
		ActionPrivacyOn:     "%s のプライバシーモードをオンにしました",
		ActionPrivacyOff:    "%s のプライバシーモードをオフにしました",
		ActionSetGeneric:    "%s の %s を %s に設定しました",
		ActionSetMulti:      "%s: %s",
		ActionMore:          "ほか +%d 件",
		ListSeparator:       "、",
	},
	"zh": {
		CatMotionLabel: "检测到移动", CatMotionPush: "移动",
		CatContactLabel: "门窗已打开", CatContactPush: "已打开",
		CatDoorbellLabel: "门铃响起", CatDoorbellPush: "门铃",
		CatLeakLabel: "检测到漏水", CatLeakPush: "漏水",
		CatSmokeLabel: "检测到烟雾", CatSmokePush: "烟雾",
		CatGasLabel: "检测到燃气", CatGasPush: "燃气",
		CatAlarmLabel: "安全警报已触发", CatAlarmPush: "警报",
		CatBatteryLabel: "电量不足", CatBatteryPush: "电量不足",
		CatOccupancyLabel: "检测到有人在场", CatOccupancyPush: "有人在场",
		CatUnlockedLabel: "门已解锁", CatUnlockedPush: "已解锁",

		Started: "已开始", Finished: "已结束", Completed: "已完成",
		Failed: "失败：%s", Manual: "手动运行", Scheduled: "定时运行",
		Sunrise: "日出时", Sunset: "日落时",
		EveryoneLeft: "所有人已离开", SomeoneArrived: "有人回来了",

		TriggerMotionOn: "%s 检测到移动", TriggerMotionOff: "%s 移动已停止",
		TriggerContactOpen: "%s 已打开", TriggerContactClose: "%s 已关闭",
		TriggerOn: "%s 已开启", TriggerOff: "%s 已关掉",
		TriggerLocked: "%s 已上锁", TriggerUnlocked: "%s 已解锁",
		TriggerDoorbell: "%s 响了", TriggerGeneric: "%s：%s %s",

		ActionClosed: "已关闭：%s", ActionOpened: "已打开：%s",
		ActionTurnedOn: "已开启：%s", ActionTurnedOff: "已关掉：%s",
		ActionLocked: "已上锁：%s", ActionUnlocked: "已解锁：%s",
		ActionTurnedOnAt:    "已开启：%s（%s%%）",
		ActionSetPosition:   "%s 已设置到 %s%%",
		ActionSetBrightness: "%s 亮度已设为 %s%%",
		ActionSetTemp:       "%s 温度已设为 %s°C",
		ActionSetColorTemp:  "%s 色温已设为 %sK",
		ActionPrivacyOn:     "已开启 %s 隐私模式",
		ActionPrivacyOff:    "已关闭 %s 隐私模式",
		ActionSetGeneric:    "%s 的 %s 已设为 %s",
		ActionSetMulti:      "%s：%s",
		ActionMore:          "另有 +%d 个",
		ListSeparator:       "、",
	},
}

// Normalize maps a language tag ("it-IT", "zh-Hans", "DE") to one of the
// supported catalog codes, falling back to English when it is not offered.
func Normalize(code string) string {
	base := strings.ToLower(strings.TrimSpace(code))
	if i := strings.IndexAny(base, "-_"); i >= 0 {
		base = base[:i]
	}
	if _, ok := catalogs[base]; ok {
		return base
	}
	return "en"
}

// For returns the catalog for a language tag, normalized and with English as
// the fallback.
func For(code string) *Messages {
	return catalogs[Normalize(code)]
}
