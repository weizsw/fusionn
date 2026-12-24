# Fusionn

Fusionn creates bilingual subtitle files for media managed by Sonarr and Radarr.

## Language

**Reference playback canvas**:
The centered 16:9 output canvas assumed when actual playback display dimensions are unavailable.
_Avoid_: Encoded video frame, detected display

**Consistent subtitle placement**:
The same proportional distance above the playback output canvas's bottom edge, including player-added letterbox bars, regardless of encoded video resolution or aspect ratio.
_Avoid_: Encoded-frame-relative placement, fixed source-pixel offset

**Consistent subtitle scale**:
The same proportional glyph height relative to the playback output canvas, including player-added letterbox bars, regardless of encoded video resolution or aspect ratio.
_Avoid_: Encoded-frame-relative font size, fixed rendered-pixel size

**Encoded letterbox bar**:
Black pixels contained within the encoded video frame.
_Avoid_: Baked-in black bar

**Player-added letterbox bar**:
Blank output-canvas space added outside the encoded video frame by the playback system to preserve aspect ratio.
_Avoid_: Encoded letterbox bar

**SDH 字幕轨**:
面向听障观众的英文字幕轨，除台词外还写出声音描述。识别依据：轨道带听障标记，或轨道标题含 SDH、hearing impaired 或单独成词的 CC。

**音效说明**:
SDH 字幕轨中整条包在括号里、描述声音而非台词的字幕，例如 `[door slams]`、`(sighs)`。行首的说话人标记不影响判断，`- [sighs]` 也是音效说明。带音乐符号的括号说明属于歌词字幕，不算音效说明；台词中夹带的括号描述（如 `(Laughs) Fine.`）和画面文字（如 `[London, 1944]`）也不算。
_Avoid_: SDH 内容（泛指整条轨）

**普通字幕**:
同一条字幕呈现一个说话人的一段连续台词。原文可以是一行或多行。

**对白字幕**:
同一条字幕分列两位说话人的台词，通常以说话人标记区分。两行字幕只有第二行带说话人标记时也算对白字幕，第一位说话人省略了标记。这里也称双人对白。

**说话人标记**:
台词行开头表示换人说话的短横线：`-`、`－`、`–` 或 `—`，后面可以有一个空格。短横线直接接数字（如 `-5`、`-50`）是负号；连续两个短横线（`--`、`——`）是破折号。这两种都不是说话人标记。
_Avoid_: 破折号（专指 `——`）

**源位置**:
源字幕指定的屏幕位置，不包含输出时为了避让其他字幕而产生的位置调整。

**台词**:
人声所表达内容的字幕，包括对白、画外音、解说和内心独白。

**画外音**:
当前画面中看不到说话人的人声，包括解说、内心独白和电话另一端的人声。画外音描述声音来源，可以与普通字幕或对白字幕重叠。

**画面文字**:
画面中可见文字的翻译字幕，例如路牌、屏幕消息和时间地点提示。
_Avoid_: 旁白（容易与人声解说混淆）

**连续画面文字组**:
时间上连续、源位置处于同一侧的一组画面文字。

**时间拆分**:
将同一段字幕内容分成前后连续显示的多个片段。

**保持显示（冻结）**:
一种语言的完整文字跨过另一种语言的片段切换，持续显示。

**歌词字幕**:
明确由唱词构成的字幕，使用原分行和明确的音乐符号（含开头未闭合的 `♪` 或 `♫`）作为保守证据，优先置于屏幕上方（Top）。未带音乐符号的跨行换行后续内容视为歌词的自然包裹延续，而非独立说话人台词；配对的纯歌词译文一并置于上方。带音乐符号的括号说明（如 `[♪ upbeat music ♪]`）同样按歌词字幕处理。配对、排版和单边字幕使用同一判定。
_Avoid_: 将普通斜体、不带音乐符号的括号台词或无音乐符号的普通画外音臆断为歌词。

**混合歌词与台词**:
单条源事件中同时包含明确唱词与说话人台词（具有 `MultiSpeaker` 或多行说话人破折号证据）。唱词部分独立保留在上方原时间窗；台词部分保留在下方，其起始时间取自已配对对边台词源的实际起始边界（在 ASS 厘秒精度下有效且满足可读片段时长），不推导任意比例时间。若缺乏可靠的对边源时间证据或 ASS 精度下时长不合法，则保守保留原台词路径不予拆分。

**分离台词角色的时间规划与普通显示覆盖区分**:
从混合歌词源分离出的普通台词角色，按自身实际文本、行结构、说话人破折号证据及合法显示时窗进行后续时间规划。原源 ID 仅用于追溯覆盖，不得读回母 cue 的歌词行造成台词复读，亦不继承无关的母 cue 多说话人保护；分离后的普通 2+2 台词在满足时长下限时仍保留 approved 2+2 同步切分优先权。
时间投影切片、单侧长句切分对边持续保持（hold）、短对白合并或排版产生的普通显示覆盖（`enText`/`zhText`）为源保持覆盖，保留源 cue 固有的 `MultiSpeaker` 与双人行证据，不得将单行显示文本误判为分离角色而豁免超上限合并。

**短对白合并**:
对于单条原生双人对白（`MultiSpeaker`），若其对边为两个连续短源事件且满足字符上限、间距与跨度约束，允许将短对边合并同屏显示，保留原生双人两行；合并后的显示窗严格保留原时空投影切片边界，不吸收前置独立普通台词或提前揭示后续对白。
