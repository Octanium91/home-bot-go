// Package wifi helps the drivers of Wi-Fi devices (its subpackages, one per
// brand) build what the bot shows of a device: states and actions with
// titles in English, Ukrainian and Russian from one vocabulary, so a Tuya
// plug and a Shelly relay read the same. The seam itself (Driver, Config,
// Found) is in package devices.
package wifi

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// word is a title in English, Ukrainian and Russian.
type word struct{ en, uk, ru string }

// The vocabulary of states and actions. A driver names a state or an
// action by one of these keys; an unknown key is used as the English title.
var vocabulary = map[string]word{
	// States.
	"on":           {"Switched on", "Увімкнено", "Включено"},
	"brightness":   {"Brightness", "Яскравість", "Яркость"},
	"color_temp":   {"Color temperature", "Колірна температура", "Цветовая температура"},
	"color":        {"Color", "Колір", "Цвет"},
	"mode":         {"Mode", "Режим", "Режим"},
	"power":        {"Power", "Потужність", "Мощность"},
	"voltage":      {"Voltage", "Напруга", "Напряжение"},
	"current":      {"Current", "Струм", "Ток"},
	"energy":       {"Energy", "Енергія", "Энергия"},
	"energy_today": {"Energy today", "Енергія за сьогодні", "Энергия за сегодня"},
	"temperature":  {"Temperature", "Температура", "Температура"},
	"humidity":     {"Humidity", "Вологість", "Влажность"},
	"pressure":     {"Pressure", "Тиск", "Давление"},
	"target_temp":  {"Target temperature", "Цільова температура", "Целевая температура"},
	"position":     {"Position", "Положення", "Положение"},
	"state":        {"State", "Стан", "Состояние"},
	"input":        {"Input", "Вхід", "Вход"},
	"battery":      {"Battery", "Батарея", "Батарея"},
	"signal":       {"Wi-Fi signal", "Сигнал Wi-Fi", "Сигнал Wi-Fi"},
	"fan_speed":    {"Fan speed", "Швидкість вентилятора", "Скорость вентилятора"},
	"illuminance":  {"Illuminance", "Освітленість", "Освещённость"},
	"motion":       {"Motion", "Рух", "Движение"},
	"contact":      {"Contact", "Контакт", "Контакт"},
	"countdown":    {"Timer", "Таймер", "Таймер"},
	"child_lock":   {"Child lock", "Блокування від дітей", "Защита от детей"},
	"fault":        {"Fault", "Несправність", "Неисправность"},
	"value":        {"Data point", "Точка даних", "Точка данных"},
	"filter_life":  {"Filter life", "Ресурс фільтра", "Ресурс фильтра"},
	"pm25":         {"PM2.5", "PM2.5", "PM2.5"},
	"co2":          {"CO₂", "CO₂", "CO₂"},
	"tvoc":         {"TVOC", "TVOC", "TVOC"},
	"alarm":        {"Alarm", "Тривога", "Тревога"},
	"indicator":    {"Indicator light", "Індикатор", "Индикатор"},
	"uptime":       {"Uptime", "Час роботи", "Время работы"},
	// Actions.
	"turn_on":        {"Turn on", "Увімкнути", "Включить"},
	"turn_off":       {"Turn off", "Вимкнути", "Выключить"},
	"toggle":         {"Toggle", "Перемкнути", "Переключить"},
	"set_brightness": {"Set brightness", "Задати яскравість", "Задать яркость"},
	"set_color_temp": {"Set color temperature", "Задати колірну температуру", "Задать цветовую температуру"},
	"set_mode":       {"Set mode", "Задати режим", "Задать режим"},
	"set_target":     {"Set temperature", "Задати температуру", "Задать температуру"},
	"set_position":   {"Set position", "Задати положення", "Задать положение"},
	"set_fan_speed":  {"Set fan speed", "Задати швидкість", "Задать скорость"},
	"set_value":      {"Set value", "Задати значення", "Задать значение"},
	"set_color":      {"Set color", "Задати колір", "Задать цвет"},
	"set_child_lock": {"Child lock", "Блокування від дітей", "Защита от детей"},
	"set_countdown":  {"Set timer", "Задати таймер", "Задать таймер"},
	"open":           {"Open", "Відкрити", "Открыть"},
	"close":          {"Close", "Закрити", "Закрыть"},
	"stop":           {"Stop", "Зупинити", "Остановить"},
	"press":          {"Press", "Натиснути", "Нажать"},
	// Names of devices.
	"plug":            {"Smart plug", "Розумна розетка", "Умная розетка"},
	"switch":          {"Switch", "Вимикач", "Выключатель"},
	"relay":           {"Relay", "Реле", "Реле"},
	"bulb":            {"Light", "Світло", "Свет"},
	"dimmer":          {"Dimmer", "Диммер", "Диммер"},
	"cover":           {"Cover", "Штора", "Штора"},
	"sensor":          {"Sensor", "Датчик", "Датчик"},
	"meter":           {"Energy meter", "Лічильник енергії", "Счётчик энергии"},
	"device":          {"Device", "Пристрій", "Устройство"},
	"thermo":          {"Thermostat", "Термостат", "Термостат"},
	"fan":             {"Fan", "Вентилятор", "Вентилятор"},
	"purifier":        {"Air purifier", "Очищувач повітря", "Очиститель воздуха"},
	"vacuum":          {"Vacuum", "Пилосос", "Пылесос"},
	"heater":          {"Heater", "Обігрівач", "Обогреватель"},
	"channel":         {"Channel", "Канал", "Канал"},
	"humidifier":      {"Humidifier", "Зволожувач", "Увлажнитель"},
	"dehumidifier":    {"Dehumidifier", "Осушувач", "Осушитель"},
	"air_conditioner": {"Air conditioner", "Кондиціонер", "Кондиционер"},
	"camera":          {"Camera", "Камера", "Камера"},
	"speaker":         {"Speaker", "Колонка", "Колонка"},
	"gateway":         {"Gateway", "Шлюз", "Шлюз"},
	"kettle":          {"Kettle", "Чайник", "Чайник"},
}

// Known reports whether key is in the vocabulary.
func Known(key string) bool {
	_, ok := vocabulary[key]
	return ok
}

// Title returns the English title of key and its translations; n > 0 adds
// the channel number ("Turn on 2"). An unknown key is its own title.
func Title(key string, n int) (string, map[string]devices.Texts) {
	w, ok := vocabulary[key]
	if !ok {
		w = word{key, "", ""}
	}
	suffix := ""
	if n > 0 {
		suffix = " " + strconv.Itoa(n)
	}
	var i18n map[string]devices.Texts
	if w.uk != "" {
		i18n = map[string]devices.Texts{
			"uk": {Title: w.uk + suffix, Name: w.uk + suffix},
			"ru": {Title: w.ru + suffix, Name: w.ru + suffix},
		}
	}
	return clip(w.en + suffix), i18n
}

// State returns a state titled by key (and channel n when n > 0).
func State(id, key, typ, unit string, n int) devices.StateDef {
	t, i18n := Title(key, n)
	return devices.StateDef{ID: id, Title: t, Type: typ, Unit: unit, I18n: i18n}
}

// Enum returns an enum state titled by key; values are shown as they are.
func Enum(id, key string, values []string, n int) devices.StateDef {
	s := State(id, key, devices.TypeEnum, "", n)
	s.Values = values
	return s
}

// Action returns an action titled by key, with its params.
func Action(id, key string, n int, confirm bool, params ...devices.Param) devices.ActionDef {
	t, i18n := Title(key, n)
	for k, v := range i18n {
		i18n[k] = devices.Texts{Title: v.Title}
	}
	return devices.ActionDef{ID: id, Title: t, Confirm: confirm, Params: params, I18n: i18n}
}

// Number returns a number param titled by key, from min to max on step.
func Number(id, key string, min, max, step float64, unit string) devices.Param {
	t, i18n := Title(key, 0)
	for k, v := range i18n {
		i18n[k] = devices.Texts{Title: v.Title}
	}
	return devices.Param{ID: id, Title: t, Type: devices.TypeNumber, Min: &min, Max: &max, Step: &step, Unit: unit, I18n: i18n}
}

// Choice returns an enum param titled by key.
func Choice(id, key string, values []string) devices.Param {
	t, i18n := Title(key, 0)
	for k, v := range i18n {
		i18n[k] = devices.Texts{Title: v.Title}
	}
	return devices.Param{ID: id, Title: t, Type: devices.TypeEnum, Values: values, I18n: i18n}
}

// Manifest returns a manifest named by the device's own name when it has
// one, else by kind (a vocabulary key: "plug", "bulb") with the brand.
func Manifest(brand, kind, name, model, fw string) *devices.Manifest {
	m := &devices.Manifest{V: devices.Version, Model: clip(strings.TrimSpace(model)), FW: clip(strings.TrimSpace(fw))}
	if name = strings.TrimSpace(name); name != "" {
		m.Name = clip(name)
		return m
	}
	b := BrandName(brand)
	t, i18n := Title(kind, 0)
	m.Name = clip(t + " " + b)
	if i18n != nil {
		m.I18n = map[string]devices.Texts{}
		for lang, x := range i18n {
			m.I18n[lang] = devices.Texts{Name: clip(x.Name + " " + b)}
		}
	}
	return m
}

// BrandName is how a brand is written.
func BrandName(brand string) string {
	switch brand {
	case devices.BrandTuya:
		return "Tuya"
	case devices.BrandXiaomi:
		return "Xiaomi"
	case devices.BrandShelly:
		return "Shelly"
	case devices.BrandTasmota:
		return "Tasmota"
	case devices.BrandYeelight:
		return "Yeelight"
	case devices.BrandSonoff:
		return "Sonoff"
	case devices.BrandMatter:
		return "Matter"
	}
	return brand
}

// clip keeps a title within what a manifest takes (64 characters).
func clip(s string) string {
	r := []rune(s)
	if len(r) > 64 {
		return string(r[:64])
	}
	return s
}

// Limit cuts the states and actions of m to what a manifest takes (32
// each), keeping the first ones: a driver lists the main ones first.
func Limit(m *devices.Manifest) {
	if len(m.States) > 32 {
		m.States = m.States[:32]
	}
	if len(m.Actions) > 32 {
		m.Actions = m.Actions[:32]
	}
}

// Check tells whether the bot takes m as a manifest: a driver's tests run
// it on every manifest the driver builds.
func Check(m *devices.Manifest) error {
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = devices.ParseManifest(body)
	return err
}
