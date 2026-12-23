# Web-Oberfläche

Die Oberfläche zeigt nie, wie der Text entsteht. Man sieht, was gerade
passiert, und die Antwort erscheint erst, wenn sie fertig ist.

## Grundsätze

- Jeder Status kommt aus einem echten Ereignis. Nichts wird geraten oder simuliert.
- Intern wird gestreamt. Der Server sammelt den Text und schickt ihn erst
  fertig an den Browser. Ausnahme: „Live-Text anzeigen“ ist eingeschaltet.
- Eine Aufgabe gehört dem Server, nicht der Seite. Neu laden oder schließen
  bricht nichts ab.
- `/v1` bleibt unverändert und streamt normal für andere Programme.
- Keine Anfragen ins Internet, alles liegt im Programm.

## Status

| Ereignis | Anzeige |
|---|---|
| Pool verbindet, prüft oder lädt | `Loading model` |
| Prompt wird gelesen | `Reading` |
| `reasoning_content` kommt | `Thinking` |
| Text in einem Codeblock, oder ein Werkzeug schreibt eine Datei | `Coding` + Dateiname, sonst Sprache |
| Shell oder Tests | `Running` |
| Websuche | `Searching` |
| Skill wird geladen | `Loading skill` |
| Text außerhalb eines Codeblocks | `Writing` |

`Running`, `Searching`, `Loading skill`, Bestätigungen und Rückfragen braucht
ein Agent. Den gibt es in RigPool noch nicht. Schnittstelle und Anzeige sind da
und getestet, der Chat löst sie nicht aus.

## Schnittstelle

Alles unter `/rigpool/chats`, gleicher Zugriffsschutz wie `/v1`. Chats liegen
nur im Speicher des Hauptrechners (höchstens 50, älteste ohne laufende Aufgabe
fallen weg).

| Aufruf | Wirkung |
|---|---|
| `POST /rigpool/chats` | neuer Chat, Antwort `{"id"}` |
| `GET /rigpool/chats/{id}` | `{"messages":[{"role","text","html"}], "task": Zustand oder null}` |
| `POST /rigpool/chats/{id}/messages` | `{"text"}` startet eine Aufgabe, 409 wenn schon eine läuft |
| `POST /rigpool/chats/{id}/retry` | letzte Frage noch einmal, wenn die Aufgabe gestoppt wurde oder scheiterte |
| `GET /rigpool/chats/{id}/events` | Server-Sent Events, mit `?live=1` auch Textstücke |
| `POST /rigpool/chats/{id}/stop` | bricht ab |
| `GET /rigpool/chats/{id}/partial` | bisheriger Text der letzten Frage nach Stopp oder Fehler, `{"text","html"}` |
| `POST /rigpool/chats/{id}/answer` | `{"id","ok","text"}` beantwortet Bestätigung oder Rückfrage |

`messages`, `retry`, `stop` und `answer` antworten mit dem Zustand. Fehler haben
das Format von `/v1`: `{"error":{"message","type","code"}}`, die Meldung ist
deutsch und darf angezeigt werden. Ohne gültigen Schlüssel kommt überall 401,
auch bei `GET /rigpool/status`. Daran erkennt die Seite, ob sie einen braucht.
Nach einem Neustart von RigPool sind die Chats weg, dann kommt 404.

Ereignisse: `state` (immer der ganze Zustand, als erstes nach jedem Verbinden,
`null` solange der Chat noch keine Aufgabe hatte), `answer` (`{"text","html"}`,
genau wenn die Aufgabe fertig ist, auch beim Verbinden danach), `text`
(`{"delta"}`, nur mit `live=1`, beim Verbinden zuerst alles Bisherige). Die
Verbindung bleibt über das Ende einer Aufgabe hinaus offen, die nächste meldet
sich mit neuer `id`.

Zustand:

```json
{
  "id": "t1",
  "phase": "running",
  "status": "Coding",
  "detail": "main.py",
  "step": 3,
  "elapsed_ms": 42000,
  "steps": [{"status": "Reading", "detail": "", "ms": 1200}],
  "slow": {"pc": "WOHNZIMMER", "ms": 61000},
  "ask": {"id": "a1", "kind": "confirm", "action": "delete", "text": "…", "options": []},
  "error": "…",
  "partial": true
}
```

`phase`: `running`, `waiting` (wartet auf den Menschen), `done`, `stopped`,
`failed`. `slow`, `ask` und `error` fehlen, wenn es nichts zu sagen gibt.
`kind`: `confirm` oder `question`. `action`: `delete`, `install`, `send`, `network`.
Bis zum ersten echten Ereignis ist `status` leer und `step` 0. Leer ist `status`
auch, solange llama-server noch einen anderen Chat bearbeitet. Die Seite zeigt
dann „Wartet“. `step` zählt alle Schritte. `steps` enthält nur fertige, und davon
höchstens die letzten 200. `partial` heißt: `/partial` hat Text. Bei `retry`
bleibt der Text des vorigen Versuchs, bis der neue eigenen hat. Die Zeit läuft im Browser ab `elapsed_ms` weiter, die Uhren müssen nicht gleich gehen.

## Seite

`GET /` liefert die Seite, `internal/web/static/x` liegt unter `/x`. Dazu kommt
`/highlight.css` mit den Farben für Code, hell und dunkel nach Systemeinstellung.
Ein Codeblock im HTML der Antwort:

```html
<pre class="chroma" data-lang="python" data-file="main.py"><code>…</code></pre>
```

`data-lang` und `data-file` fehlen, wenn nichts bekannt ist. Bilder werden zu Links.
Links öffnen einen neuen Tab. Ein Zeilenumbruch des Modells bleibt ein Zeilenumbruch.

Nach jeder Aktion und jeder Unterbrechung lädt die Seite den Chat neu und hört
dann auf die Ereignisse. So stimmt sie auch, wenn ein anderer Tab weitergemacht hat.
Browser erlauben nur sechs Verbindungen für alle Tabs zusammen. Deshalb gibt ein
Tab im Hintergrund seine ab, sobald ein anderer eine braucht, und fragt nur noch
ab und zu nach. Holt man ihn nach vorn, ist er sofort wieder aktuell.

## Was das Modell zu sehen bekommt

Alle beantworteten Fragen mit ihren Antworten, dann die neue Frage. Überlegungen
des Modells gehören nicht dazu. Eine gestoppte Frage geht zusammen mit der
nächsten an das Modell („nein, lieber in Python“), eine gescheiterte fällt weg,
weil sie selbst der Grund sein kann. Ist der Kontext mitten in der Antwort voll,
gilt die Aufgabe als gescheitert, der bisherige Text bleibt abrufbar.

## Hänger

Kommt 60 Sekunden lang kein Token und kein Ereignis, erscheint „Dauert länger
als üblich“ mit dem PC, der gerade dran ist. Den erkennt der Hauptrechner am
Tunnel: Hat er zuletzt etwas an den Worker geschickt und noch nichts zurück,
rechnet der Worker, sonst der Hauptrechner. Auf reine Übertragungen antwortet der
Worker nicht, danach ist wieder der Hauptrechner dran. Beim Laden und Lesen zählt
auch Verkehr im Tunnel als Lebenszeichen. Wartet die Aufgabe auf den Menschen, läuft die Frist nicht.

## Sicherheit

- Modelltext ist nicht vertrauenswürdig. Der Server wandelt Markdown in HTML um.
  Rohes HTML zeigt er als Text, gefährliche Links lässt er weg.
- Das Umwandeln ist begrenzt. Sehr große Tabellen und sehr viele Links erscheinen
  als einfacher Text, Code nach zwei Sekunden Rechenzeit ohne Farben.
- Strenge Content-Security-Policy, nur eigene Skripte und Stile.
- Ist ein API-Schlüssel gesetzt, fragt die Seite ihn einmal ab. Er steht nie in
  einer Adresse.
