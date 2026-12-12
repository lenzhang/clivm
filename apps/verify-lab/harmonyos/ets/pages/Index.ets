import relationalStore from '@ohos.data.relationalStore'
import window from '@ohos.window'

const BLUE = '#205BDB'
const LIGHT = '#EDF3F8'
const DARK = '#101B2C'
const ITEMS: number[] = [1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16]

@Entry
@Component
struct Index {
  @State count: number = 0
  @State draft: string = ''
  @State tasks: number = 0
  @State last: string = 'Loading'
  @State dark: boolean = false
  @State sync: boolean = false
  @State selected: string = 'None'
  @State inspector: boolean = false
  @State canAdd: boolean = false
  private db?: relationalStore.RdbStore
  private input: TextInputController = new TextInputController()

  aboutToAppear(): void {
    this.updateBars()
    this.openDatabase()
  }

  private async openDatabase(): Promise<void> {
    try {
      const db = await relationalStore.getRdbStore(this.getUIContext().getHostContext()!, {
        name: 'verifylab.db', securityLevel: relationalStore.SecurityLevel.S1
      })
      await db.executeSql('CREATE TABLE IF NOT EXISTS tasks (id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT NOT NULL)')
      const result = await db.querySql('SELECT COUNT(*) FROM tasks')
      try {
        if (result.goToFirstRow()) {
          this.tasks = result.getLong(0)
        }
      } finally {
        result.close()
      }
      this.db = db
      this.canAdd = true
      this.last = 'Ready'
    } catch (error) {
      this.last = 'Database unavailable'
    }
  }

  private async addTask(): Promise<void> {
    const title = this.draft.trim()
    if (!this.db || !this.canAdd || !title) {
      return
    }
    this.canAdd = false
    this.input.stopEditing()
    try {
      await this.db.insert('tasks', { title: title })
      this.tasks++
      this.draft = ''
      this.last = 'Added ' + title
    } catch (error) {
      this.last = 'Could not save task'
    } finally {
      this.canAdd = true
    }
  }

  private async updateBars(): Promise<void> {
    const bg = this.dark ? DARK : LIGHT
    const win = await window.getLastWindow(this.getUIContext().getHostContext()!)
    await win.setWindowSystemBarProperties({
      statusBarColor: bg, navigationBarColor: bg,
      isStatusBarLightIcon: this.dark, isNavigationBarLightIcon: this.dark
    })
  }

  private ink(): string {
    return this.dark ? '#F1F6FF' : '#10243F'
  }

  private muted(): string {
    return this.dark ? '#B0C2DB' : '#506580'
  }

  private card(): string {
    return this.dark ? '#1D2C43' : '#FFFFFF'
  }

  private inset(): string {
    return this.dark ? '#2B3E59' : '#EEF4FA'
  }

  private accent(): string {
    return this.dark ? '#91BEFF' : '#174FCA'
  }

  private closeInspector(): void {
    this.inspector = false
    this.last = 'Inspector closed'
  }

  onBackPress(): boolean {
    if (!this.inspector) {
      return false
    }
    this.closeInspector()
    return true
  }

  @Builder
  header() {
    Row({ space: 10 }) {
      Image($r('app.media.icon')).width(36).height(36)
      Text('CLIVM Verify Lab • HarmonyOS')
        .fontColor(this.ink()).fontWeight(FontWeight.Bold)
        .maxFontSize(21).minFontSize(15).maxLines(1).layoutWeight(1)
    }.width('100%')
    Row({ space: 9 }) {
      Circle().width(8).height(8).fill(this.dark ? '#52E2BF' : '#008973')
      Text('Last: ' + this.last).id('lastAction')
        .fontColor(this.dark ? '#A2F3DB' : '#0B6158').fontWeight(FontWeight.Medium)
        .fontSize(14).maxLines(1).textOverflow({ overflow: TextOverflow.Ellipsis }).layoutWeight(1)
    }
    .width('100%').height(40).padding({ left: 14, right: 14 }).borderRadius(14)
    .backgroundColor(this.dark ? '#123E42' : '#D3F1E9')
  }

  @Builder
  counterButton(label: string, key: string, increment: number) {
    Button(label, { type: ButtonType.Normal }).id(key)
      .width('18%').height(44).borderRadius(13).fontSize(16).fontWeight(FontWeight.Medium)
      .backgroundColor(increment ? BLUE : this.inset()).fontColor(increment ? '#FFFFFF' : this.accent())
      .onClick(() => {
        this.count = increment ? this.count + increment : 0
        this.last = label
      })
  }

  @Builder
  counter() {
    Row({ space: 7 }) {
      Text('Counter: ' + this.count).id('counter').layoutWeight(1)
        .fontSize(20).fontWeight(FontWeight.Bold).fontColor(this.ink())
      this.counterButton('+1', 'plusOne', 1)
      this.counterButton('+5', 'plusFive', 5)
      this.counterButton('Zero', 'zero', 0)
    }.width('100%').padding(14).backgroundColor(this.card()).borderRadius(18)
  }

  @Builder
  form() {
    Column({ space: 10 }) {
      Row({ space: 8 }) {
        TextInput({ placeholder: 'Type task name...', text: this.draft, controller: this.input })
          .id('taskName').layoutWeight(1).height(46).fontSize(15).borderRadius(13)
          .fontColor(this.ink()).backgroundColor(this.inset()).placeholderColor(this.muted())
          .enterKeyType(EnterKeyType.Done)
          .onChange((value: string) => { this.draft = value })
          .onSubmit(() => { this.addTask() })
        Button('Add Task', { type: ButtonType.Normal }).id('addTask')
          .height(46).width(102).fontSize(16).fontColor('#FFFFFF')
          .borderRadius(13).backgroundColor(BLUE).enabled(this.canAdd)
          .onClick(() => { this.addTask() })
      }.width('100%')
      Text('Tasks: ' + this.tasks).id('taskCount').fontSize(16)
        .fontWeight(FontWeight.Medium).fontColor(this.muted())
    }
    .alignItems(HorizontalAlign.Start).width('100%').padding(14)
    .backgroundColor(this.card()).borderRadius(18)
  }

  @Builder
  settings() {
    Row({ space: 10 }) {
      Row() {
        Text('Dark Theme').fontSize(15).fontColor(this.ink()).fontWeight(FontWeight.Medium)
        Toggle({ type: ToggleType.Switch, isOn: this.dark })
          .id('darkTheme').selectedColor(BLUE)
          .onChange((on: boolean) => {
            this.dark = on
            this.last = 'Dark Theme ' + (on ? 'On' : 'Off')
            this.updateBars()
          })
      }
      .justifyContent(FlexAlign.SpaceBetween).layoutWeight(1).height(60)
      .padding({ left: 12, right: 10 }).backgroundColor(this.card()).borderRadius(18)
      Row() {
        Text('Auto Sync').fontSize(15).fontColor(this.ink()).fontWeight(FontWeight.Medium)
        Toggle({ type: ToggleType.Switch, isOn: this.sync })
          .id('autoSync').selectedColor(BLUE)
          .onChange((on: boolean) => {
            this.sync = on
            this.last = 'Auto Sync ' + (on ? 'On' : 'Off')
          })
      }
      .justifyContent(FlexAlign.SpaceBetween).layoutWeight(1).height(60)
      .padding({ left: 12, right: 10 }).backgroundColor(this.card()).borderRadius(18)
    }.width('100%')
  }

  @Builder
  itemList() {
    Column({ space: 10 }) {
      Row() {
        Text('GESTURES').fontSize(12).letterSpacing(1.5).fontColor(this.muted())
          .fontWeight(FontWeight.Bold)
        Text('Selected: ' + this.selected).id('selection').fontSize(15)
          .fontColor(this.accent()).fontWeight(FontWeight.Medium)
      }.width('100%').justifyContent(FlexAlign.SpaceBetween)
      List({ space: 4 }) {
        ForEach(ITEMS, (item: number) => {
          ListItem() {
            Row({ space: 12 }) {
              Circle().width(16).height(16)
                .fill(this.selected === 'Item #' + item ? BLUE : this.card())
                .stroke(this.selected === 'Item #' + item ? this.accent() : '#99ADC6').strokeWidth(1.5)
              Text('Item #' + item).fontSize(16).fontWeight(FontWeight.Medium)
                .fontColor(this.selected === 'Item #' + item ? this.accent() : this.ink())
            }
            .width('100%').height(44).padding({ left: 12 }).borderRadius(12)
            .backgroundColor(this.selected === 'Item #' + item ?
              (this.dark ? '#25467A' : '#D9E8FF') : (item % 2 ? this.inset() : this.card()))
          }
          .id('item' + item)
          .onClick(() => {
            this.selected = 'Item #' + item
            this.last = this.selected
          })
        }, (item: number) => item.toString())
      }
      .id('items').width('100%').layoutWeight(1).scrollBar(BarState.On)
      .edgeEffect(EdgeEffect.None)
    }
    .width('100%').layoutWeight(1).padding(14).backgroundColor(this.card()).borderRadius(18)
  }

  @Builder
  inspectorSheet() {
    Column({ space: 18 }) {
      Text('Verify Lab Inspector').id('inspectorTitle')
        .fontSize(22).fontWeight(FontWeight.Bold).fontColor(this.ink())
      Column({ space: 12 }) {
        Text('Counter: ' + this.count).fontColor(this.ink())
        Text('Tasks: ' + this.tasks).fontColor(this.ink())
        Text('Dark Theme: ' + (this.dark ? 'On' : 'Off')).fontColor(this.ink())
        Text('Auto Sync: ' + (this.sync ? 'On' : 'Off')).fontColor(this.ink())
        Text('Selected: ' + this.selected).fontColor(this.accent()).fontWeight(FontWeight.Bold)
      }
      .width('100%').padding(18).alignItems(HorizontalAlign.Start)
      .backgroundColor(this.inset()).borderRadius(16)
      Button('Close Inspector', { type: ButtonType.Normal }).id('closeInspector')
        .width('100%').height(48).fontSize(17).fontColor('#FFFFFF')
        .backgroundColor(BLUE).borderRadius(14).onClick(() => { this.closeInspector() })
    }.width('84%').padding(22).backgroundColor(this.card()).borderRadius(24)
  }

  build() {
    Stack() {
      Column({ space: 12 }) {
        this.header()
        this.counter()
        this.form()
        this.settings()
        this.itemList()
        Button('Open Inspector', { type: ButtonType.Normal }).id('openInspector')
          .width('100%').height(50).fontSize(17).fontColor('#FFFFFF')
          .borderRadius(16).backgroundColor(BLUE)
          .onClick(() => {
            this.last = 'Inspector'
            this.inspector = true
          })
      }
      .width('100%').height('100%').padding({ left: 16, right: 16, top: 12, bottom: 10 })
      .backgroundColor(this.dark ? DARK : LIGHT).enabled(!this.inspector)

      if (this.inspector) {
        Stack() {
          this.inspectorSheet()
        }
        .width('100%').height('100%').backgroundColor('#99060D1B')
        .transition(TransitionEffect.OPACITY)
      }
    }.width('100%').height('100%')
  }
}
