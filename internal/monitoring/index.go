package monitoring

import _ "embed"

// chartJS is Chart.js 4.1.2's chart.umd.js, served by the Monitoring server
// so the dashboard works without internet access.
//
//go:embed assets/chart.umd.js
var chartJS []byte

var index = `
<!DOCTYPE html>
<html lang="en">

<head>
  <meta charset="UTF-8" />
  <meta http-equiv="X-UA-Compatible" content="IE=edge" />
  <meta name="viewport" content="width=device-width, initial-scale=1.0" />
  <title>Monitor</title>
</head>
<style>
  * {
    font-family: system-ui, -apple-system, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
  }

  body {
    margin: 20px 0;
    padding: 0;
    background-color: #f7f7f7;
    height: 100%;
    box-sizing: border-box;
  }

  .box-container {
    background-color: white;
    width: 24%;
    border-radius: 10px;
    border: 1px solid #e4e4e4;
    margin-right: 10px;
    margin-top: 10px;
    padding: 16px 2px;
  }

  .box-container>.title {
    width: 100%;
    text-align: center;
    font-size: 20px;
    margin-bottom: 20px;
  }

  .box-container>.title>.entry {
    font-size: 14px;
    color: #6b6b6b;
    margin-top: 4px;
  }

  .backend-detail {
    display: grid;
    justify-content: center;
    font-size: 14px;
    grid-template-columns: auto auto auto;
    column-gap: 12%;
    grid-template-rows: 30px;
  }
</style>

<body>
  <div style="
        width: 100%;
        display: flex;
        justify-content: center;
        align-items: center;
        flex-wrap: wrap;
      ">
    <div id="box-container" class="box-container">
      <div class="title">Cpu</div>
      <canvas id="cpu"></canvas>
    </div>

    <div id="box-container" class="box-container">
      <div class="title">Memory</div>
      <canvas id="ram"></canvas>
    </div>

    <div id="box-container" class="box-container">
      <div class="title">Goroutine Count</div>
      <canvas id="total_goroutine"></canvas>
    </div>
    <div id="box-container" class="box-container">
      <div class="title">Open Conn Count</div>
      <canvas id="open_conn_count"></canvas>

    </div>
  </div>
  <div>
    <h2 align="center" style="margin-top: 56px;">
      Servers
    </h2>
  </div>
  <div id="backends" style="
      width: 100%;
      display: flex;
      justify-content: center;
      align-items: center;
      flex-wrap: wrap;
    ">
  </div>
</body>
<script src="/assets/chart.umd.js"></script>
<script>
  const dateFormatter = (date) => {
    const hours = date.getHours();
    const minute = date.getMinutes();
    const second = date.getSeconds();

    return hours + ":" + minute + ":" + second;
  };

  const cpu = document.getElementById("cpu");
  const ram = document.getElementById("ram");

  const totalGoroutine = document.getElementById("total_goroutine");
  const openConnCount = document.getElementById("open_conn_count");

  const backendsContainer = document.getElementById("backends")

  const generalOption = {
    animations: false,
    elements: {
      point: {
        radius: 0.2,
        hitRadius: 20,
      },
    },
  };

  const cpuChart = new Chart(cpu, {
    type: "line",
    data: {
      labels: [],
      datasets: [
        {
          label: "Process Percent",
          data: [],
          fill: true,
        },
        {
          label: "Total Percent",
          data: [],
          fill: true,
        },
      ],
    },
    options: {
      ...generalOption,
      scales: {
        y: {
          min: 0,
          max: 100,
          beginAtZero: true,
          ticks: {
            callback: function (value) {
              return value + "%";
            },
          },
        },
      },
    },
  });

  const ramChart = new Chart(ram, {
    type: "line",
    data: {
      labels: [],
      datasets: [
        {
          label: "Process Percent",
          data: [],
          fill: true,
        },
        {
          label: "Total Percent",
          data: [],
          fill: true,
        },
      ],
    },
    options: {
      ...generalOption,
      scales: {
        y: {
          min: 0,
          max: 100,
          beginAtZero: true,
          ticks: {
            callback: function (value) {
              return value + "%";
            },
          },
        },
      },
    },
  });

  const totalGoroutineChart = new Chart(totalGoroutine, {
    type: "line",
    data: {
      labels: [],
      datasets: [
        {
          label: "Goroutine Count",
          data: [],
          fill: true,
        },
      ],
    },
    options: {
      ...generalOption,
      scales: {
        y: {
          beginAtZero: true,
        },
      },
    },
  });

  const openConnCountChart = new Chart(openConnCount, {
    type: "line",
    data: {
      labels: [],
      datasets: [
        {
          label: "Connection Count",
          data: [],
          fill: true,
        },
      ],
    },
    options: {
      ...generalOption,
      scales: {
        y: {
          beginAtZero: true,
        },
      },
    },
  });

  const backendCards = new Map();

  const addPoint = (chart, timestamp, values) => {
    if (chart.data.labels.length > 50) {
      chart.data.labels.shift();
      chart.data.datasets.forEach((dataset) => dataset.data.shift());
    }
    chart.data.labels.push(timestamp);
    values.forEach((value, datasetIndex) => chart.data.datasets[datasetIndex].data.push(value));
    chart.update();
  };

  const fetchDatas = () => {
    fetch("/stats")
      .then((res) => res.json())
      .then(({ cpu, memory, backends, total_goroutine, open_conn_count }) => {
        const timestamp = dateFormatter(new Date());

        cpuChart.data.datasets[0].label = "Process Percent (" + cpu.process_percent.toFixed(2) + "%)";
        cpuChart.data.datasets[1].label = "Total Percent (" + cpu.total_percent.toFixed(2) + "%)";
        addPoint(cpuChart, timestamp, [cpu.process_percent.toFixed(2), cpu.total_percent.toFixed(2)]);

        ramChart.data.datasets[0].label = "Process Percent (" + memory.process_percent.toFixed(2) + "%)";
        ramChart.data.datasets[1].label = "Total Percent (" + memory.total_percent.toFixed(2) + "%)";
        addPoint(ramChart, timestamp, [memory.process_percent.toFixed(2), memory.total_percent.toFixed(2)]);

        addPoint(totalGoroutineChart, timestamp, [total_goroutine]);
        addPoint(openConnCountChart, timestamp, [open_conn_count]);

        showBackendCards(backends, timestamp);
      });
  };

  const showBackendCards = (backends, timestamp) => {
    removeCardsOfGoneBackends(new Set(backends.map(({ backend_hash }) => backend_hash)));

    backends.forEach((backend, position) => {
      const card = backendCards.get(backend.backend_hash) || createBackendCard(backend, position);
      const cardAtPosition = backendsContainer.children[position];
      if (cardAtPosition !== card.container) {
        backendsContainer.insertBefore(card.container, cardAtPosition || null);
      }
      addPoint(card.chart, timestamp, [backend.conns_count]);
      updateBackendDetail(card, backend);
    });
  };

  const removeCardsOfGoneBackends = (backendHashesInStats) => {
    backendCards.forEach((card, backend_hash) => {
      if (!backendHashesInStats.has(backend_hash)) {
        card.chart.destroy();
        card.container.remove();
        backendCards.delete(backend_hash);
      }
    });
  };

  const createBackendCard = ({ backend_hash, addr, entry }, position) => {
    const container = document.createElement("div");
    container.classList.add("box-container");
    container.style.paddingBottom = "15px";
    backendsContainer.insertBefore(container, backendsContainer.children[position] || null);

    const title = container.appendChild(document.createElement("div"));
    title.classList.add("title");
    title.textContent = addr;
    if (entry && entry !== addr) {
      const entryLine = title.appendChild(document.createElement("div"));
      entryLine.classList.add("entry");
      entryLine.textContent = entry;
    }

    const chart = createBackendChart(container.appendChild(document.createElement("canvas")));

    const detailDiv = container.appendChild(document.createElement("div"));
    detailDiv.classList.add("backend-detail");
    ["Total Req Count", "Avg Res Time", "Last Use Time"].forEach((heading) => {
      detailDiv.appendChild(document.createElement("h4")).textContent = heading;
    });

    const card = {
      container,
      chart,
      totalReqCount: detailDiv.appendChild(document.createElement("p")),
      avgResTime: detailDiv.appendChild(document.createElement("p")),
      lastUseTime: detailDiv.appendChild(document.createElement("p")),
    };
    backendCards.set(backend_hash, card);
    return card;
  };

  const createBackendChart = (backendCanvas) =>
    new Chart(backendCanvas, {
      type: "line",
      data: {
        labels: [],
        datasets: [
          {
            label: "Connection Count",
            data: [],
            fill: true,
          },
        ],
      },
      options: {
        ...generalOption,
        scales: {
          y: {
            beginAtZero: true,
          },
        },
      },
    });

  const updateBackendDetail = (card, { total_req_count, avg_res_time, last_use_time }) => {
    card.totalReqCount.textContent = total_req_count;
    card.avgResTime.textContent = avg_res_time.toFixed(2) + " ms";
    card.lastUseTime.textContent = new Date(last_use_time).toLocaleString();
  };

  fetchDatas();
  setInterval(() => {
    fetchDatas();
  }, 3000);
</script>

</html>
`
