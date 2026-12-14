import QtQuick
import Quickshell.Io
import qs.Commons
import qs.Commons as Commons
import qs.Ui
import "Status.js" as Status

BarWidget {
  id: root
  moduleName: "syna.status"
  implicitWidth: button.implicitWidth
  implicitHeight: button.implicitHeight

  property var snapshot: null
  property bool popupOpen: false
  property bool initialized: false
  readonly property string binary: String(setting("binary", ""))
  readonly property bool monitoring: setting("enabled", true)
  readonly property string syncPhase: monitoring ? Status.phase(snapshot) : "disabled"
  readonly property string summary: strings.t(syncPhase)
  readonly property bool failure: ["error", "purged"].indexOf(syncPhase) >= 0
  readonly property bool caution: ["warning", "blocked", "pending", "legacy", "unknown"].indexOf(syncPhase) >= 0
  readonly property var paths: Status.roots(snapshot)

  function close() { popupOpen = false }
  function restartWatcher() {
    watcher.running = false
    snapshot = null
    Qt.callLater(function() { watcher.running = root.monitoring && root.binary.length > 0 })
  }
  Component.onCompleted: {
    initialized = true
    restartWatcher()
  }
  onBinaryChanged: if (initialized) restartWatcher()
  onMonitoringChanged: if (initialized) restartWatcher()

  Translations { id: strings; directory: Qt.resolvedUrl("i18n") }

  Process {
    id: watcher
    command: [root.binary, "status", "--watch"]
    stdout: SplitParser {
      onRead: function(data) {
        try {
          if (data.length > 2097152) throw new Error("Status too large")
          root.snapshot = JSON.parse(data)
        } catch (e) {
          root.snapshot = { connection_state: "daemon_unavailable" }
        }
      }
    }
    onExited: root.snapshot = null
  }

  Timer {
    interval: 5000
    running: root.monitoring && root.binary.length > 0 && !watcher.running
    repeat: true
    onTriggered: watcher.running = true
  }

  WidgetButton {
    id: button
    anchors.fill: parent
    bar: root.bar
    text: root.vertical ? Status.icon(root.syncPhase) : "Syna " + Status.icon(root.syncPhase)
    tooltipText: "Syna · " + root.summary
    active: root.failure
    foreground: root.caution ? Commons.Color.warning : (root.bar ? root.bar.barForeground : Commons.Color.foreground)
    onPressed: root.popupOpen = !root.popupOpen
  }

  PopupCard {
    id: popup
    anchorItem: root
    bar: root.bar
    owner: root
    open: root.popupOpen
    contentWidth: popup.fittedContentWidth(Style.space(360))
    contentHeight: popup.fittedContentHeight(column.implicitHeight)

    Flickable {
      anchors.fill: parent
      contentHeight: column.implicitHeight
      clip: true
      boundsBehavior: Flickable.StopAtBounds

      Column {
        id: column
        width: parent.width
        spacing: Style.space(10)

        Text {
          width: parent.width
          textFormat: Text.PlainText
          text: "Syna"
          color: Commons.Color.popups.text
          font.family: Style.font.family
          font.pixelSize: Style.font.subtitle
          font.bold: true
        }
        Text {
          width: parent.width
          textFormat: Text.PlainText
          text: root.summary
          wrapMode: Text.Wrap
          color: root.failure ? Commons.Color.urgent : (root.caution ? Commons.Color.warning : Commons.Color.popups.text)
          font.family: Style.font.family
          font.pixelSize: Style.font.body
        }
        Text {
          width: parent.width
          textFormat: Text.PlainText
          text: root.snapshot ? String(root.snapshot.server_url || "").slice(0, 2048) : ""
          visible: text.length > 0
          wrapMode: Text.WrapAnywhere
          color: Commons.Color.popups.text
          font.family: Style.font.family
          font.pixelSize: Style.font.body
        }
        Text {
          width: parent.width
          textFormat: Text.PlainText
          readonly property real count: root.snapshot ? (root.snapshot.pending_ops || 0) : 0
          text: strings.tn("pendingCount", count).arg(Commons.I18n.formatNumber(count))
          visible: count > 0
          color: Commons.Color.popups.text
          font.family: Style.font.family
          font.pixelSize: Style.font.body
        }
        Text {
          width: parent.width
          textFormat: Text.PlainText
          text: Status.details(root.snapshot)
          visible: text.length > 0
          wrapMode: Text.WrapAnywhere
          color: Commons.Color.warning
          font.family: Style.font.family
          font.pixelSize: Style.font.body
        }
        Text {
          textFormat: Text.PlainText
          text: strings.t("folders")
          visible: root.paths.length > 0
          color: Commons.Color.popups.text
          font.family: Style.font.family
          font.pixelSize: Style.font.body
          font.bold: true
        }
        Repeater {
          model: root.paths
          Text {
            required property var modelData
            width: column.width
            textFormat: Text.PlainText
            text: String(modelData.home_rel_path || "").slice(0, 2048) + "\n" + strings.t(modelData.state === "blocked_nonempty" ? "blocked_nonempty" : "active")
            wrapMode: Text.WrapAnywhere
            color: modelData.state === "blocked_nonempty" ? Commons.Color.warning : Commons.Color.popups.text
            font.family: Style.font.family
            font.pixelSize: Style.font.body
          }
        }
        Text {
          width: parent.width
          textFormat: Text.PlainText
          text: strings.t("monitoring")
          wrapMode: Text.Wrap
          color: Commons.Color.popups.text
          font.family: Style.font.family
          font.pixelSize: Style.font.body
          opacity: 0.65
        }
        Button {
          text: strings.t(root.monitoring ? "pause" : "resume")
          onClicked: {
            if (root.bar) root.bar.run(root.monitoring ? "omarchy bar set syna.status enabled false --json" : "omarchy bar set syna.status enabled true --json")
          }
        }
      }
    }
  }
}
