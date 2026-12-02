#if DEBUG
import HistoryCore
import SwiftUI

struct FoodDayDemoScreen: View {
    private struct Request: Hashable {
        let day: String
        let refresh: Int
    }

    private struct Response {
        let request: Request
        let result: FoodDaySummaryResult?
        let context: FoodDayContextResult?
    }

    let presenter: HistoryPresenter
    @Environment(\.dismiss) private var dismiss
    @State private var selection = Date.now
    @State private var refresh = 0
    @State private var response: Response?
    @State private var isSaving = false
    @State private var actionStatus: String?

    private var calendar: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = .autoupdatingCurrent
        return calendar
    }

    private var lastSelectableDate: Date {
        let today = Date.now
        return calendar.date(byAdding: .day, value: 1, to: today) ?? today
    }

    var body: some View {
        let request = Request(day: serverDay, refresh: refresh)
        let loading = response?.request != request
        NavigationStack {
            Form {
                DatePicker("Дата", selection: $selection, in: ...lastSelectableDate, displayedComponents: .date)
                    .disabled(isSaving)
                    .accessibilityIdentifier("foodDay.date")
                if loading {
                    ProgressView().accessibilityIdentifier("foodDay.loading")
                } else {
                    summary(response?.result)
                    sleepControls(response?.context, request: request)
                }
                if let actionStatus {
                    Text(actionStatus).foregroundStyle(.secondary)
                        .accessibilityIdentifier("foodDay.actionStatus")
                }
            }
            .environment(\.calendar, calendar)
            .navigationTitle("Пищевой день")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Готово") { dismiss() }
                        .disabled(isSaving)
                }
                ToolbarItem(placement: .topBarTrailing) {
                    Button("Обновить", systemImage: "arrow.clockwise") {
                        actionStatus = nil
                        refresh += 1
                    }
                    .disabled(loading || isSaving || presenter.foodDayNeedsSignIn)
                    .accessibilityIdentifier("foodDay.refresh")
                }
            }
        }
        .interactiveDismissDisabled(isSaving)
        .onChange(of: selection) { _, _ in actionStatus = nil }
        .task(id: request) {
            let loaded = await presenter.foodDaySummary(date: request.day)
            guard !Task.isCancelled else { return }
            let context = await presenter.foodDayContext(date: request.day)
            guard !Task.isCancelled else { return }
            response = Response(request: request, result: loaded, context: context)
        }
    }

    @ViewBuilder
    private func sleepControls(_ result: FoodDayContextResult?, request: Request) -> some View {
        if let loaded = result as? FoodDayContextResult.Loaded {
            FoodDaySleepControls(presenter: presenter, context: loaded.context, isSaving: $isSaving) { message in
                actionStatus = message
                refresh += 1
            }
            .id(request)
        } else if !(result is FoodDayContextResult.AuthRequired) {
            Section("Сон") {
                Text("Не удалось открыть настройки пищевого дня.")
                    .foregroundStyle(.secondary)
            }
        }
    }

    @ViewBuilder
    private func summary(_ result: FoodDaySummaryResult?) -> some View {
        switch result {
        case let loaded as FoodDaySummaryResult.Loaded:
            let day = loaded.summary
            if day.mealCount == 0 {
                status("Нет приёмов с указанным временем")
            } else {
                Section {
                    LabeledContent("Приёмы с указанным временем", value: day.mealCount.formatted())
                        .accessibilityIdentifier("foodDay.mealCount")
                    LabeledContent("Белок по учтённым данным", value: formattedProtein(day))
                        .accessibilityIdentifier("foodDay.protein")
                }
            }
        case is FoodDaySummaryResult.TimeZoneRequired:
            status("Для пищевого дня нужно указать часовой пояс аккаунта.")
        case is FoodDaySummaryResult.AuthRequired:
            status("Войдите снова, чтобы открыть пищевой день.")
        case is FoodDaySummaryResult.Offline:
            status("Пищевой итог недоступен без связи с сервером.")
        default:
            status("Не удалось загрузить пищевой итог.")
        }
    }

    private func status(_ message: String) -> some View {
        Text(message).foregroundStyle(.secondary).accessibilityIdentifier("foodDay.status")
    }

    private var serverDay: String {
        let components = calendar.dateComponents([.year, .month, .day], from: selection)
        return String(format: "%04d-%02d-%02d", components.year ?? 0, components.month ?? 0, components.day ?? 0)
    }

    private func formattedProtein(_ summary: FoodDaySummary) -> String {
        func grams(_ amount: Int64) -> String {
            (Double(amount) / 1000).formatted(.number.precision(.fractionLength(0...3)))
        }
        if let total = summary.totalProteinMg {
            if total.min != total.max {
                return "\(grams(total.min))–\(grams(total.max)) г"
            }
            let prefix = summary.estimatedProteinMg == nil ? "" : "≈ "
            return "\(prefix)\(grams(total.min)) г"
        }
        if let known = summary.knownProteinMg {
            return "\(grams(known.int64Value)) г"
        }
        return "Неизвестен"
    }
}
#endif
