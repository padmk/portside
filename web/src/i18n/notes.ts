import type { Locale } from '../state/prefs'

type Rule = [RegExp, (m: RegExpMatchArray) => string]

/** Polish renderings of the daemon's status notes, which arrive in English. */
const pl: Rule[] = [
  [/^waiting for readiness$/, () => 'czeka na gotowość'],
  [/^waiting for port (\d+)$/, (m) => `czeka na port ${m[1]}`],
  [/^waiting for (.+)$/, (m) => `czeka na ${m[1]}`],
  [/^exited with code (-?\d+)$/, (m) => `zakończył się z kodem ${m[1]}`],
  [/^exited on its own$/, () => 'zakończył się sam'],
  [/^ended during the upgrade; exit code unknown$/, () => 'zakończone podczas aktualizacji; kod wyjścia nieznany'],
  [/^port (\d+) is used by (.+) \(pid (\d+)\)$/, (m) => `port ${m[1]} zajmuje ${m[2]} (pid ${m[3]})`],
  [/^port (\d+) is already in use$/, (m) => `port ${m[1]} jest już zajęty`],
  [/^directory not found: (.+)$/, (m) => `brak katalogu: ${m[1]}`],
  [/^failed to start: (.+)$/, (m) => `nie udało się uruchomić: ${m[1]}`],
  [/^dependency (\S+) failed: (.+)$/, (m) => `zależność ${m[1]} nie powiodła się: ${translateNote('pl', m[2] ?? '')}`],
  [/^no permission to use the Docker socket$/, () => 'brak uprawnień do gniazda Dockera'],
  [/^start failed: the start command did not finish in 5 minutes$/, () => 'nie udało się uruchomić: polecenie startu nie skończyło się w 5 minut'],
  [/^start failed: ([\s\S]+)$/, (m) => `nie udało się uruchomić: ${m[1]}`],
  [/^docker context (\S+) not found$/, (m) => `nie znaleziono kontekstu Dockera ${m[1]}`],
  [/^no container engine found; set docker_start in the config$/, () => 'nie znaleziono silnika kontenerów; ustaw docker_start w konfiguracji'],
  [/^Docker runs as a system service: run `sudo systemctl start docker`$/, () => 'Docker działa jako usługa systemowa: uruchom `sudo systemctl start docker`'],
  [/^the engine runs on another computer; start it there$/, () => 'silnik działa na innym komputerze; uruchom go tam'],
  [/^Rancher Desktop uses containerd, which has no Docker API: choose dockerd \(moby\) as its container engine$/, () => 'Rancher Desktop używa containerd, który nie ma API Dockera: wybierz dockerd (moby) jako silnik kontenerów'],
  [/^dependency (\S+) did not become ready: (.+)$/, (m) => `zależność ${m[1]} nie była gotowa: ${m[2]}`],
  [/^listening on (.+), not (\d+): does the command use \{PORT\}\?$/, (m) => `nasłuchuje na ${m[1]}, a nie na ${m[2]}: czy polecenie używa {PORT}?`],
  [/^not listening on (\S+)$/, (m) => `nie nasłuchuje na ${m[1]}`],
  [/^health (\S+) answers (\d+)$/, (m) => `sprawdzenie stanu ${m[1]} zwraca ${m[2]}`],
]

const plSuffixes: Rule[] = [
  [/, restart (\d+) of (\d+) in (\S+)$/, (m) => `, restart ${m[1]} z ${m[2]} za ${m[3]}`],
  [/; gave up after (\d+) restarts$/, (m) => `; bez kolejnych prób (restarty: ${m[1]})`],
]

export function translateNote(locale: Locale, note: string): string {
  if (locale !== 'pl' || !note) return note
  let suffix = ''
  let base = note
  for (const [re, fn] of plSuffixes) {
    const m = base.match(re)
    if (m && m.index !== undefined) {
      suffix = fn(m) + suffix
      base = base.slice(0, m.index)
    }
  }
  for (const [re, fn] of pl) {
    const m = base.match(re)
    if (m) return fn(m) + suffix
  }
  return note
}
